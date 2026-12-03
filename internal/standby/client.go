// Copyright 2026 MongoDB Inc
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package standby reads and writes the standby cluster disaster recovery (DR)
// state file directly in blob storage, bypassing the Ops Manager API so the
// break-glass failover remains available when Ops Manager is unreachable.
// Provider-specific implementations live in s3_client.go and azure_client.go;
// this file holds the provider-agnostic contract.
package standby

import (
	"context"
	"errors"
	"fmt"
)

// ErrPreconditionFailed mirrors the agent's blobstore error: returned when an
// If-Match conditional write loses a race against a concurrent writer.
var ErrPreconditionFailed = errors.New("precondition failed")

// ErrObjectDoesNotExist is returned when the DR state object is not found.
var ErrObjectDoesNotExist = errors.New("object does not exist")

type StateStore interface {
	// FetchDRState retrieves the DR status file. Returns the parsed state and
	// the ETag for use in conditional writes, or (nil, "", nil) if absent (404).
	// A 403 is returned as an error, never collapsed into (nil, "", nil):
	// whether it is ambiguous between "absent" and "denied" is provider
	// specific (S3 without s3:ListBucket cannot distinguish; Azure can), so
	// implementations keep the cause and their guidance on the error.
	FetchDRState(ctx context.Context) (*RemoteDRState, string, error)
	// FetchClusterStatus retrieves the cluster status object published next to
	// the DR status file. Returns an error if the object is absent.
	FetchClusterStatus(ctx context.Context) (*ClusterStatus, error)
	// ConditionalPutDRState writes the DR status file guarded by If-Match on
	// the expected ETag. Returns ErrPreconditionFailed on a lost race.
	ConditionalPutDRState(ctx context.Context, newState *RemoteDRState, expectedETag string) error
	// FullPath returns the human-readable storage path for messages.
	FullPath() string
}

// TriggerFailover reads the current remote state, applies the Standby ->
// PromoteStandby failover, and writes it back.
// On a lost race (ErrPreconditionFailed) it re-reads and retries once.
func TriggerFailover(ctx context.Context, store StateStore) (*RemoteDRState, error) {
	for attempt := 0; attempt < 2; attempt++ {
		current, etag, err := store.FetchDRState(ctx)
		if err != nil {
			return nil, err
		}
		if current == nil {
			return nil, fmt.Errorf("no DR state file found at %s; check your standby-clusters configuration", store.FullPath())
		}

		if err := current.ApplyFailover(); err != nil {
			return nil, err
		}

		if err := store.ConditionalPutDRState(ctx, current, etag); err != nil {
			if errors.Is(err, ErrPreconditionFailed) {
				continue
			}
			return nil, err
		}
		return current, nil
	}
	return nil, fmt.Errorf("the DR state file at %s changed while writing; re-run the command", store.FullPath())
}
