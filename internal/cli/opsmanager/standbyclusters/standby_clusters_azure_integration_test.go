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

//go:build integration

package standbyclusters_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/creack/pty"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/standby"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The Azure twins of the MinIO suite: they run the standby-clusters commands
// of the real mongocli binary against a throwaway Azurite container (the
// Azure Blob emulator), exercising the --provider azure wiring — profile
// save, provider switch, and the real azblob client against real container
// semantics. Skipped when no docker daemon is available.

const (
	// Azurite's fixed development account and its well-known development key
	// (a valid base64 key the shared-key credential accepts).
	azuriteAccount   = "devstoreaccount1"
	azuriteDevKey    = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==" // #nosec G101 -- public Azurite development key, not a credential
	azuriteContainer = "mcli-standby-it"
	azuriteImage     = "mcr.microsoft.com/azure-storage/azurite:3.34.0"
)

// startAzurite launches an Azurite blob service and returns the blob service
// URL including the account path segment Azurite requires:
// http://127.0.0.1:<port>/devstoreaccount1, plus a shared-key client into it.
func startAzurite(t *testing.T) (endpoint string, client *azblob.Client) {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)

	ctr, err := testcontainers.GenericContainer(context.Background(),
		testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image: azuriteImage,
				// --skipApiVersionCheck: the pinned Azurite release predates the
				// API version the azblob client sends; the emulator otherwise
				// rejects every request with InvalidHeaderValue.
				Cmd:          []string{"azurite", "--blobHost", "0.0.0.0", "--skipApiVersionCheck"},
				ExposedPorts: []string{"10000/tcp"},
				WaitingFor:   wait.ForListeningPort("10000/tcp"),
			},
			Started: true,
		})
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	port, err := ctr.MappedPort(context.Background(), "10000/tcp")
	require.NoError(t, err)
	endpoint = "http://127.0.0.1:" + port.Port() + "/" + azuriteAccount

	cred, err := azblob.NewSharedKeyCredential(azuriteAccount, azuriteDevKey)
	require.NoError(t, err)
	client, err = azblob.NewClientWithSharedKeyCredential(endpoint, cred, nil)
	require.NoError(t, err)
	_, err = client.CreateContainer(context.Background(), azuriteContainer, nil)
	require.NoError(t, err)
	return endpoint, client
}

// azureSeedObject writes raw blob bytes to the test container (the DR state
// JSON, or the cluster_status_v1 BSON the agent publishes).
func azureSeedObject(t *testing.T, client *azblob.Client, key string, body []byte) {
	t.Helper()
	_, err := client.UploadBuffer(context.Background(), azuriteContainer, key, body, nil)
	require.NoError(t, err)
}

func azureSeedState(t *testing.T, client *azblob.Client, key string, state standby.RemoteDRState) {
	t.Helper()
	body, err := json.Marshal(state)
	require.NoError(t, err)
	azureSeedObject(t, client, key, body)
}

// azureFetchState reads a blob back as a DR state document.
func azureFetchState(t *testing.T, client *azblob.Client, key string) standby.RemoteDRState {
	t.Helper()
	resp, err := client.DownloadStream(context.Background(), azuriteContainer, key, nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var state standby.RemoteDRState
	require.NoError(t, json.Unmarshal(body, &state))
	return state
}

// azureEndpointFlags are the non-interactive configure flags for the Azurite
// store: provider azure plus the account, key, container, and the custom
// endpoint that points the azblob client at the emulator.
func azureEndpointFlags(endpoint string) []string {
	return []string{
		"--provider", "azure",
		"--azureAccountName", azuriteAccount,
		"--azureAccessKey", azuriteDevKey,
		"--azureContainerName", azuriteContainer,
		"--azureEndpoint", endpoint,
	}
}

func TestConfigureDescribeFailoverAzure(t *testing.T) {
	endpoint, client := startAzurite(t)
	home := t.TempDir()
	key := "it/configure-describe-failover/dr_status.json"
	azureSeedState(t, client, key, standbyDoc())

	// run configure with non-interactive flags.
	args := append([]string{"standby-clusters", "configure"}, append(azureEndpointFlags(endpoint), "--stateFileKey", key)...)
	stdout, stderr, err := runCLI(t, home, args...)
	require.NoError(t, err, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Verified access")

	// describe with no flags: the profile persisted above carries the Azure
	// settings, so nothing else is needed.
	stdout, stderr, err = runCLI(t, home, "standby-clusters", "describe")
	require.NoError(t, err, "stderr: %s", stderr)
	assert.Contains(t, stdout, standby.StateStandby)
	assert.Contains(t, stdout, testCluster)

	// describe -o json returns the full document.
	stdout, stderr, err = runCLI(t, home, "standby-clusters", "describe", "-o", "json")
	require.NoError(t, err, "stderr: %s", stderr)
	var doc standby.RemoteDRState
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc))
	assert.Equal(t, standby.StateStandby, doc.State)
	assert.Equal(t, "1", doc.Version)

	// failover --force promotes the standby cluster in the blob.
	stdout, stderr, err = runCLI(t, home, "standby-clusters", "failover", "--force")
	require.NoError(t, err, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Failover triggered")
	written := azureFetchState(t, client, key)
	assert.Equal(t, standby.StatePromoteStandby, written.State)
	assert.Equal(t, standby.StateStandby, written.PreviousState)
	assert.Equal(t, "2", written.Version)

	// describe after the failover reports the promoted state.
	stdout, stderr, err = runCLI(t, home, "standby-clusters", "describe", "-o", "json")
	require.NoError(t, err, "stderr: %s", stderr)
	doc = standby.RemoteDRState{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc))
	assert.Equal(t, standby.StatePromoteStandby, doc.State)
	assert.Equal(t, standby.StateStandby, doc.PreviousState)
	assert.Equal(t, "2", doc.Version)

	// a second failover is refused.
	_, stderr, err = runCLI(t, home, "standby-clusters", "failover", "--force")
	require.Error(t, err)
	assert.Contains(t, stderr, "a failover can only be triggered from")
}

// Unlike S3's AccessDenied ambiguity, Azure answers a wrong shared key with a
// clean 403; the CLI's message must point at the Azure settings.
func TestDescribeBadCredentialsAzure(t *testing.T) {
	endpoint, client := startAzurite(t)
	home := t.TempDir()
	key := "it/bad-credentials/dr_status.json"
	azureSeedState(t, client, key, standbyDoc())

	flags := append([]string{"standby-clusters", "describe"},
		append(azureEndpointFlags(endpoint), "--stateFileKey", key,
			"--azureAccessKey", strings.Repeat("A", 44))...)
	_, stderr, err := runCLI(t, home, flags...)
	require.Error(t, err)
	assert.Contains(t, stderr, "verify the storage account name, container, and access key")
}

func TestLagIntegrationAzure(t *testing.T) {
	endpoint, client := startAzurite(t)
	home := t.TempDir()

	prefix := "it/lag"
	drKey := prefix + "/dr_status_rs0.json"
	// The DR file makes configure's smoke test pass; the cluster status object
	// is the sibling the lag command reads.
	azureSeedState(t, client, drKey, standbyDoc())
	azureSeedObject(t, client, prefix+"/cluster_status_v1.bson", standby.LoadTestClusterStatusBytes(t))

	// Configure once: it persists the profile that the flagless lag calls read.
	args := append([]string{"standby-clusters", "configure"}, append(azureEndpointFlags(endpoint), "--stateFileKey", drKey)...)
	_, stderr, err := runCLI(t, home, args...)
	require.NoError(t, err, "stderr: %s", stderr)

	t.Run("reports the cluster lag", func(t *testing.T) {
		stdout, stderr, err := runCLI(t, home, "standby-clusters", "lag")
		require.NoError(t, err, "stderr: %s", stderr)
		assert.Equal(t, "estimated data loss: 40s\nstandby lag: 50s\n", stdout)
	})

	t.Run("--shards reports the per-shard lag", func(t *testing.T) {
		stdout, stderr, err := runCLI(t, home, "standby-clusters", "lag", "--shards")
		require.NoError(t, err, "stderr: %s", stderr)
		// The shard value is the published lagSeconds (30 in the fixture), relayed verbatim.
		assert.Equal(t, "estimated data loss: 40s\nrs0: 30s of oplog pending apply\nstandby lag: 50s\n", stdout)
	})

	t.Run("-o json reports the full cluster status object", func(t *testing.T) {
		stdout, stderr, err := runCLI(t, home, "standby-clusters", "lag", "-o", "json")
		require.NoError(t, err, "stderr: %s", stderr)

		var got struct {
			ClusterStatus struct {
				EstimatedDataLossSeconds *float64 `json:"estimatedDataLossSeconds"`
			} `json:"clusterStatus"`
			ShardStatus []struct {
				ShardID    string   `json:"shardId"`
				LagSeconds *float64 `json:"lagSeconds"`
			} `json:"shardStatus"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), "output was: %s", stdout)
		require.NotNil(t, got.ClusterStatus.EstimatedDataLossSeconds)
		assert.InEpsilon(t, 40.0, *got.ClusterStatus.EstimatedDataLossSeconds, 0.0001)
		require.Len(t, got.ShardStatus, 1)
		assert.Equal(t, "rs0", got.ShardStatus[0].ShardID)
		require.NotNil(t, got.ShardStatus[0].LagSeconds)
		assert.InEpsilon(t, 30.0, *got.ShardStatus[0].LagSeconds, 0.0001)
	})
}

// The agent has published the DR state file but not yet the cluster status
// object: lag must fail with the pointer to the publishing build.
func TestLagIntegrationMissingStatusObjectAzure(t *testing.T) {
	endpoint, client := startAzurite(t)
	home := t.TempDir()

	prefix := "it/lag-missing"
	drKey := prefix + "/dr_status_rs0.json"
	azureSeedState(t, client, drKey, standbyDoc())

	args := append([]string{"standby-clusters", "configure"}, append(azureEndpointFlags(endpoint), "--stateFileKey", drKey)...)
	_, stderr, err := runCLI(t, home, args...)
	require.NoError(t, err, "stderr: %s", stderr)

	_, stderr, err = runCLI(t, home, "standby-clusters", "lag")
	require.Error(t, err)
	assert.Contains(t, stderr, "cluster status object not found")
	assert.Contains(t, stderr, "running a build that publishes cluster status")
}

// Passing --azureAccessKey explicitly must suppress the interactive access
// key prompt even at a real terminal (parity with --awsSecretKey, and what
// the configure help promises). Drives the real binary under a PTY, so the
// prompt path is actually exercised — runCLI's pipes are not a terminal.
func TestConfigureAzure_NoPromptWhenKeyFlagGiven(t *testing.T) {
	endpoint, client := startAzurite(t)
	home := t.TempDir()
	key := "it/no-prompt-key/dr_status.json"
	azureSeedState(t, client, key, standbyDoc())

	args := append([]string{"ops-manager", "standby-clusters", "configure"}, azureEndpointFlags(endpoint)...)
	args = append(args, "--stateFileKey", key)
	cmd := exec.Command(cliBinary, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
	}
	tty, err := pty.Start(cmd)
	require.NoError(t, err)
	defer tty.Close()

	// The reader goroutine owns out until readDone is closed; the test only
	// reads out after that, so there is no concurrent access.
	var out bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := tty.Read(buf)
			out.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}()

	// If the prompt fires anyway (the bug), answer it with Enter so
	// configure can finish instead of hanging until the test timeout.
	time.Sleep(2 * time.Second)
	_, _ = tty.Write([]byte("\n"))

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	select {
	case err := <-waitErr:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("configure did not finish within 30s")
	}

	// Once the child has exited the PTY read returns EIO/EOF, so the reader
	// goroutine terminates; wait for it before touching out.
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("PTY reader did not finish after the process exited")
	}

	assert.NotContains(t, out.String(), "Azure storage account access key:",
		"--azureAccessKey was passed; configure must not prompt for it")
}
