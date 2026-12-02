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

package standby

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
)

// AzureStateStore reads and writes the DR state file in Azure Blob Storage.
type AzureStateStore struct {
	client     *azblob.Client
	container  string
	key        string
	serviceURL string
}

// NewAzureStateStore builds an AzureStateStore from storage-account-key
// credentials. The ctx parameter mirrors NewS3StateStore's signature; the
// shared-key client needs no ambient context to construct.
func NewAzureStateStore(_ context.Context, creds AzureCredentials, key string) (*AzureStateStore, error) {
	client, err := newRawAzureClient(creds)
	if err != nil {
		return nil, err
	}
	return &AzureStateStore{
		client:     client,
		container:  creds.ContainerName,
		key:        key,
		serviceURL: creds.serviceURL(),
	}, nil
}

// compile-time check that AzureStateStore satisfies the provider-agnostic contract.
var _ StateStore = (*AzureStateStore)(nil)

// FetchDRState retrieves the DR status file from Blob Storage.
// Returns the parsed state and the ETag for use in conditional writes.
// Returns (nil, "", nil) if the blob does not exist. Unlike S3, Blob Storage
// answers a GET for an absent blob with a clean 404 BlobNotFound regardless of
// the caller's list permissions, so a 404 is unambiguously "absent" — there is
// no S3-style 403 ambiguity between "missing" and "denied". A 403 means the
// shared key is wrong or the account/container is denied access.
func (s *AzureStateStore) FetchDRState(ctx context.Context) (*RemoteDRState, string, error) {
	resp, err := s.client.DownloadStream(ctx, s.container, s.key, nil)
	if err != nil {
		switch azureStatusCode(err) {
		case http.StatusNotFound:
			return nil, "", nil
		case http.StatusForbidden:
			return nil, "", fmt.Errorf(
				"DR state file not accessible at %s: check your standby-clusters configuration; verify the storage account name, container, and access key: %w",
				s.FullPath(), err,
			)
		}
		return nil, "", fmt.Errorf("error fetching DR state from %s: %w", s.FullPath(), err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("error reading DR state body from %s: %w", s.FullPath(), err)
	}

	state, err := UnmarshalRemoteDRState(body)
	if err != nil {
		return nil, "", fmt.Errorf("error parsing DR state from %s: %w", s.FullPath(), err)
	}

	etag := ""
	if resp.ETag != nil {
		etag = string(*resp.ETag)
	}
	return state, etag, nil
}

// ConditionalPutDRState writes the DR status file to Blob Storage, guarded by
// If-Match on the expected ETag. Returns ErrPreconditionFailed if the blob
// was modified since the last read, allowing the caller to retry.
func (s *AzureStateStore) ConditionalPutDRState(ctx context.Context, newState *RemoteDRState, expectedETag string) error {
	data, err := newState.Marshal()
	if err != nil {
		return fmt.Errorf("error marshaling DR state for %s: %w", s.FullPath(), err)
	}

	ifMatch := azcore.ETag(expectedETag)
	// UploadBuffer, not UploadStream: the DR document is a few hundred bytes,
	// so the single-shot upload expresses the intent directly instead of
	// spinning up the chunked-block machinery.
	_, err = s.client.UploadBuffer(ctx, s.container, s.key, data, &azblob.UploadBufferOptions{
		HTTPHeaders: &blob.HTTPHeaders{BlobContentType: to.Ptr("application/json")},
		AccessConditions: &blob.AccessConditions{
			ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: &ifMatch},
		},
	})
	if err != nil {
		if azureStatusCode(err) == http.StatusPreconditionFailed {
			return fmt.Errorf(
				"conditional write precondition failed; key=%s, container=%s: %w",
				s.key, s.container, ErrPreconditionFailed,
			)
		}
		return fmt.Errorf("conditional write failed; key=%s, container=%s: %w", s.key, s.container, err)
	}
	return nil
}

func (s *AzureStateStore) FullPath() string {
	return s.path(s.key)
}

// path returns the human-readable URL for the given blob key in this store.
func (s *AzureStateStore) path(key string) string {
	return fmt.Sprintf("%s/%s/%s", s.serviceURL, s.container, key)
}

// FetchClusterStatus retrieves and decodes the cluster_status_v1 object that
// the agent publishes alongside the DR state file, in the same container.
func (s *AzureStateStore) FetchClusterStatus(ctx context.Context) (*ClusterStatus, error) {
	key, err := ClusterStatusKey(s.key)
	if err != nil {
		return nil, err
	}
	path := s.path(key)

	resp, err := s.client.DownloadStream(ctx, s.container, key, nil)
	if err != nil {
		switch azureStatusCode(err) {
		case http.StatusNotFound:
			return nil, fmt.Errorf(
				"cluster status object not found at %s; the standby pair must be switchover-capable (linked) and running a build that publishes cluster status",
				path,
			)
		case http.StatusForbidden:
			// Unlike S3, a 403 on Azure is unambiguous access denial (see
			// FetchDRState): lead with that diagnosis instead of the not-found
			// prose, so a rotated key sends the user to their credentials.
			return nil, fmt.Errorf("cluster status object not accessible at %s: verify the storage account name, container, and access key: %w", path, err)
		}
		return nil, fmt.Errorf("error fetching cluster status from %s: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading cluster status body from %s: %w", path, err)
	}

	status, err := UnmarshalClusterStatus(body)
	if err != nil {
		return nil, fmt.Errorf("error parsing cluster status from %s: %w", path, err)
	}
	return status, nil
}

// azureStatusCode extracts the HTTP status code from an azblob error,
// mirroring s3StatusCode. Non-HTTP errors return -1.
func azureStatusCode(err error) int {
	var respErr *azcore.ResponseError
	if !errors.As(err, &respErr) {
		return -1
	}
	return respErr.StatusCode
}
