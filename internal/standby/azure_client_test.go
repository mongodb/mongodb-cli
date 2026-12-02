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

//go:build unit

package standby

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Azure state store tests
//
// These tests drive the real azblob client against an in-process httptest
// server that speaks just enough of the Azure Blob REST protocol. They mirror
// the S3 state store tests in s3_client_test.go: unlike the MockStateStore
// tests (which stub the StateStore interface), they exercise
// (*AzureStateStore).FetchDRState / ConditionalPutDRState / FetchClusterStatus
// directly, through the production constructor.
//
// The fake ignores the SharedKey Authorization header entirely, so any
// base64-decodable key works; the Azurite well-known dev key is used for
// realism. Injected server failures use 501, not 500: azcore retries
// 408/429/500/502/503/504 but not 501, so the error surfaces immediately
// instead of after seconds of retry backoff.
// ---------------------------------------------------------------------------

const (
	testAzureAccount   = "testaccount"
	testAzureContainer = "standby-unit-container"
	testAzureDRKey     = "cluster-A/dr_status_rs0.json"
	// testAzureAccountKey is Azurite's well-known development account key: a
	// valid base64 key, so azblob.NewSharedKeyCredential accepts it.
	testAzureAccountKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==" // #nosec G101 -- public Azurite development key, not a credential
)

// azureStandbyDoc returns a Standby DR state document for the Azure tests.
// client_test.go has an identical helper (standbyDoc), but that file is the
// black-box standby_test package, so it is not visible here.
func azureStandbyDoc() *RemoteDRState {
	return &RemoteDRState{
		State:         StateStandby,
		ClusterName:   "rs1",
		Version:       "1",
		LastModified:  "2026-08-19T12:25:23Z",
		SchemaVersion: "1",
	}
}

// azureFakeBlob is a blob served by fakeAzure: body plus the ETag returned
// (and required by conditional writes).
type azureFakeBlob struct {
	body []byte
	etag string
}

// azureBlob wraps a body with the initial ETag every first-upload blob gets.
func azureBlob(body []byte) azureFakeBlob {
	return azureFakeBlob{body: body, etag: `"etag-0"`}
}

// fakeAzure is a minimal Blob service endpoint. Blob requests arrive as
// GET/PUT /<container>/<key> because the azblob client builds blob URLs as
// serviceURL + "/" + container + "/" + key.
type fakeAzure struct {
	mu           sync.Mutex
	blobs        map[string]azureFakeBlob // key -> blob served with 200
	fail403      map[string]bool          // key -> serve 403 AuthorizationFailure
	fail501      map[string]bool          // key -> serve 501 (covers the wrapped-error path)
	conflictOnce bool                     // the next conditional PUT 412s, then normal service
	etagSeq      int
}

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/"+testAzureContainer+"/")

	f.mu.Lock()
	defer f.mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		if f.fail403[key] {
			writeAzureError(w, http.StatusForbidden, "AuthorizationFailure", "Access is denied.")
			return
		}
		if f.fail501[key] {
			writeAzureError(w, http.StatusNotImplemented, "InternalError", "injected failure")
			return
		}
		blob, ok := f.blobs[key]
		if !ok {
			writeAzureError(w, http.StatusNotFound, "BlobNotFound", "The specified blob does not exist.")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", blob.etag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(blob.body)
	case http.MethodPut:
		blob, ok := f.blobs[key]
		if !ok {
			// An If-Match against a missing blob is a failed condition, not a
			// create: Azure answers 412 ConditionNotMet.
			writeAzureError(w, http.StatusPreconditionFailed, "ConditionNotMet", "The condition specified using HTTP conditional header(s) is not met.")
			return
		}
		if f.conflictOnce {
			f.conflictOnce = false
			writeAzureError(w, http.StatusPreconditionFailed, "ConditionNotMet", "injected conflict")
			return
		}
		if r.Header.Get("If-Match") != blob.etag {
			writeAzureError(w, http.StatusPreconditionFailed, "ConditionNotMet", "The condition specified using HTTP conditional header(s) is not met.")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.etagSeq++
		etag := fmt.Sprintf(`"etag-%d"`, f.etagSeq)
		f.blobs[key] = azureFakeBlob{body: body, etag: etag}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusCreated)
	default:
		writeAzureError(w, http.StatusMethodNotAllowed, "UnsupportedHttpVerb", "This operation isn't supported.")
	}
}

// writeAzureError emits the Blob Storage XML error envelope. The HTTP status
// is what azureStatusCode classifies on; x-ms-error-code is what the SDK
// surfaces as the ResponseError code, so both are kept realistic.
func writeAzureError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("x-ms-error-code", code)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(
		w,
		`<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`,
		code, message,
	)
}

func startFakeAzure(t *testing.T, blobs map[string]azureFakeBlob) (*fakeAzure, string) {
	t.Helper()
	f := &fakeAzure{blobs: blobs, fail403: map[string]bool{}, fail501: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

// newTestAzureStore builds the store through the same production constructor
// the CLI uses, pointing the azblob client at the httptest server via the
// custom endpoint knob and the shared-key test credentials.
func newTestAzureStore(t *testing.T, endpoint, key string) *AzureStateStore {
	t.Helper()
	store, err := NewAzureStateStore(context.Background(), AzureCredentials{
		AccountName:   testAzureAccount,
		AccountKey:    testAzureAccountKey,
		ContainerName: testAzureContainer,
		Endpoint:      endpoint,
	}, key)
	require.NoError(t, err)
	return store
}

func TestNewAzureStateStore(t *testing.T) {
	t.Run("custom endpoint drives the full path", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, nil)
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		assert.Equal(t, endpoint+"/"+testAzureContainer+"/"+testAzureDRKey, store.FullPath())
	})

	t.Run("default endpoint derives from the account name", func(t *testing.T) {
		store, err := NewAzureStateStore(context.Background(), AzureCredentials{
			AccountName:   testAzureAccount,
			AccountKey:    testAzureAccountKey,
			ContainerName: testAzureContainer,
		}, testAzureDRKey)
		require.NoError(t, err)
		assert.Equal(t,
			"https://"+testAzureAccount+".blob.core.windows.net/"+testAzureContainer+"/"+testAzureDRKey,
			store.FullPath(),
		)
	})

	t.Run("missing fields are rejected", func(t *testing.T) {
		tests := []struct {
			name  string
			creds AzureCredentials
			want  string
		}{
			{"account name", AzureCredentials{AccountKey: testAzureAccountKey, ContainerName: testAzureContainer}, "a storage account name must be provided"},
			{"container name", AzureCredentials{AccountName: testAzureAccount, AccountKey: testAzureAccountKey}, "a container name must be provided"},
			{"account key", AzureCredentials{AccountName: testAzureAccount, ContainerName: testAzureContainer}, "a storage account access key must be provided"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := NewAzureStateStore(context.Background(), tt.creds, testAzureDRKey)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.want)
			})
		}
	})

	t.Run("malformed account key is rejected", func(t *testing.T) {
		_, err := NewAzureStateStore(context.Background(), AzureCredentials{
			AccountName:   testAzureAccount,
			AccountKey:    "not-base64!",
			ContainerName: testAzureContainer,
		}, testAzureDRKey)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid storage account key")
	})
}

func TestAzureStateStore_FetchDRState(t *testing.T) {
	standbyJSON, err := azureStandbyDoc().Marshal()
	require.NoError(t, err)

	t.Run("found decodes the state and etag", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		state, etag, err := store.FetchDRState(context.Background())
		require.NoError(t, err)
		require.NotNil(t, state)
		assert.Equal(t, StateStandby, state.State)
		assert.Equal(t, "rs1", state.ClusterName)
		assert.Equal(t, "1", state.Version)
		assert.Equal(t, `"etag-0"`, etag)
	})

	// Unlike S3, a 404 is unambiguous on Azure: no s3:ListBucket equivalent is
	// needed, so absence maps cleanly onto the (nil, "", nil) contract.
	t.Run("missing blob returns nil state and no error", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		state, etag, err := store.FetchDRState(context.Background())
		require.NoError(t, err)
		assert.Nil(t, state)
		assert.Empty(t, etag)
	})

	t.Run("server error is wrapped, not treated as absent", func(t *testing.T) {
		f, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		f.fail501[testAzureDRKey] = true
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		state, etag, err := store.FetchDRState(context.Background())
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, etag)
		assert.Contains(t, err.Error(), "error fetching DR state from "+store.FullPath())
		assert.NotContains(t, err.Error(), "not accessible")
	})

	t.Run("forbidden blob returns the access error with the cause preserved", func(t *testing.T) {
		f, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		f.fail403[testAzureDRKey] = true
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		state, etag, err := store.FetchDRState(context.Background())
		require.Error(t, err)
		assert.Nil(t, state)
		assert.Empty(t, etag)
		assert.Contains(t, err.Error(), "not accessible")
		assert.Contains(t, err.Error(), "verify the storage account name, container, and access key")
		assert.Contains(t, err.Error(), store.FullPath())
		// The original SDK cause must be preserved, not discarded.
		assert.Contains(t, err.Error(), "AuthorizationFailure")
		// 403 must take the access-error path, not the generic wrapped error.
		assert.NotContains(t, err.Error(), "error fetching DR state")
	})
}

func TestAzureStateStore_FetchClusterStatus(t *testing.T) {
	fixture, err := os.ReadFile("testdata/cluster_status_v1.bson")
	require.NoError(t, err)

	statusKey, err := ClusterStatusKey(testAzureDRKey)
	require.NoError(t, err)
	require.Equal(t, "cluster-A/cluster_status_v1.bson", statusKey)

	t.Run("found decodes the cluster status", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{statusKey: azureBlob(fixture)})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		status, err := store.FetchClusterStatus(context.Background())
		require.NoError(t, err)
		require.NotNil(t, status)
		assert.Equal(t, uint32(1), status.SchemaVersion)
		require.NotNil(t, status.ClusterStatus.EstimatedDataLossSeconds)
		assert.InEpsilon(t, 40.0, *status.ClusterStatus.EstimatedDataLossSeconds, 0.0001)
		require.Len(t, status.ShardStatus, 1)
		assert.Equal(t, "rs0", status.ShardStatus[0].ShardID)
		require.NotNil(t, status.ShardStatus[0].LagSeconds)
		assert.InEpsilon(t, 30.0, *status.ShardStatus[0].LagSeconds, 0.0001)
	})

	t.Run("missing blob reports not found", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		status, err := store.FetchClusterStatus(context.Background())
		require.Error(t, err)
		assert.Nil(t, status)
		assert.Contains(t, err.Error(), "cluster status object not found")
		assert.Contains(t, err.Error(), statusKey)
		assert.NotContains(t, err.Error(), "error fetching cluster status")
	})

	t.Run("server error is wrapped, not misclassified as not found", func(t *testing.T) {
		f, endpoint := startFakeAzure(t, map[string]azureFakeBlob{statusKey: azureBlob(fixture)})
		f.fail501[statusKey] = true
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		status, err := store.FetchClusterStatus(context.Background())
		require.Error(t, err)
		assert.Nil(t, status)
		assert.Contains(t, err.Error(), "error fetching cluster status from")
		assert.Contains(t, err.Error(), statusKey)
		assert.NotContains(t, err.Error(), "cluster status object not found")
	})

	t.Run("forbidden blob reports access denied, not a linking problem", func(t *testing.T) {
		// Unlike S3, a 403 on Azure is unambiguous access denial — the message
		// must lead with that diagnosis (rotated key, wrong account), not with
		// the not-found prose that sends the user chasing cluster linking.
		f, endpoint := startFakeAzure(t, map[string]azureFakeBlob{statusKey: azureBlob(fixture)})
		f.fail403[statusKey] = true
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		status, err := store.FetchClusterStatus(context.Background())
		require.Error(t, err)
		assert.Nil(t, status)
		assert.Contains(t, err.Error(), "not accessible")
		assert.Contains(t, err.Error(), "verify the storage account name, container, and access key")
		assert.Contains(t, err.Error(), statusKey)
		// The original SDK cause must be preserved, not discarded.
		assert.Contains(t, err.Error(), "AuthorizationFailure")
		// 403 must take the access-denied path, not the not-found or generic one.
		assert.NotContains(t, err.Error(), "switchover-capable")
		assert.NotContains(t, err.Error(), "error fetching cluster status")
	})
}

func TestAzureStateStore_ConditionalPutDRState(t *testing.T) {
	standbyJSON, err := azureStandbyDoc().Marshal()
	require.NoError(t, err)

	promoted := azureStandbyDoc()
	require.NoError(t, promoted.ApplyFailover())

	t.Run("matching etag writes the state", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		require.NoError(t, store.ConditionalPutDRState(context.Background(), promoted, `"etag-0"`))

		// The write must be persisted in the store.
		state, _, err := store.FetchDRState(context.Background())
		require.NoError(t, err)
		require.NotNil(t, state)
		assert.Equal(t, StatePromoteStandby, state.State)
		assert.Equal(t, "2", state.Version)
	})

	t.Run("stale etag returns ErrPreconditionFailed and leaves the blob untouched", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		err := store.ConditionalPutDRState(context.Background(), promoted, `"etag-someone-else-wrote"`)
		require.ErrorIs(t, err, ErrPreconditionFailed)

		state, _, err := store.FetchDRState(context.Background())
		require.NoError(t, err)
		require.NotNil(t, state)
		assert.Equal(t, StateStandby, state.State, "a lost race must not overwrite the newer state")
		assert.Equal(t, "1", state.Version)
	})

	t.Run("missing blob with If-Match returns ErrPreconditionFailed", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		err := store.ConditionalPutDRState(context.Background(), promoted, `"etag-0"`)
		require.ErrorIs(t, err, ErrPreconditionFailed)
	})
}

// TestAzureStateStore_TriggerFailover runs the whole break-glass flow against
// the real azblob client path: read, promote, conditional write — including
// the once-retry on a lost race that the ticket's acceptance criteria require.
func TestAzureStateStore_TriggerFailover(t *testing.T) {
	standbyJSON, err := azureStandbyDoc().Marshal()
	require.NoError(t, err)

	t.Run("promotes a standby cluster and persists the new state", func(t *testing.T) {
		_, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		written, err := TriggerFailover(context.Background(), store)
		require.NoError(t, err)
		assert.Equal(t, StatePromoteStandby, written.State)
		assert.Equal(t, "2", written.Version)

		state, _, err := store.FetchDRState(context.Background())
		require.NoError(t, err)
		assert.Equal(t, StatePromoteStandby, state.State)
		assert.Equal(t, "2", state.Version)
	})

	t.Run("re-reads and retries once when the conditional write loses a race", func(t *testing.T) {
		f, endpoint := startFakeAzure(t, map[string]azureFakeBlob{testAzureDRKey: azureBlob(standbyJSON)})
		f.conflictOnce = true
		store := newTestAzureStore(t, endpoint, testAzureDRKey)

		written, err := TriggerFailover(context.Background(), store)
		require.NoError(t, err)
		// The retry must recompute the promotion from the re-read state.
		assert.Equal(t, StatePromoteStandby, written.State)
		assert.Equal(t, "2", written.Version)
	})
}
