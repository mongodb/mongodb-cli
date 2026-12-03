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

package standbyclusters

import (
	"bytes"
	"testing"

	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/config"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/flag"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/standby"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/test"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentials_AuthModeInference(t *testing.T) {
	tests := []struct {
		name     string
		opts     opts
		expected standby.AuthMode
	}{
		{
			name:     "explicit auth mode wins",
			opts:     opts{authMode: string(standby.AuthModeCredentialsChain), roleARN: "arn:aws:iam::123:role/r"},
			expected: standby.AuthModeCredentialsChain,
		},
		{
			name:     "role ARN infers assumeRole",
			opts:     opts{roleARN: "arn:aws:iam::123:role/r"},
			expected: standby.AuthModeAssumeRole,
		},
		{
			name:     "access key infers staticCredentials",
			opts:     opts{accessKey: "AKIAEXAMPLE"},
			expected: standby.AuthModeStaticCredentials,
		},
		{
			name:     "nothing set falls back to the credentials chain",
			opts:     opts{},
			expected: standby.AuthModeCredentialsChain,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.opts.credentials().AuthMode)
		})
	}
}

func TestCredentials_RegionAndPathStyle(t *testing.T) {
	t.Run("defaults to us-east-1 and virtual-hosted style", func(t *testing.T) {
		c := (&opts{}).credentials()
		assert.Equal(t, defaultAWSRegion, c.Region)
		assert.False(t, c.UsePathStyle)
	})
	t.Run("custom endpoint implies path style", func(t *testing.T) {
		c := (&opts{region: "eu-west-1", endpoint: "http://localhost:9000"}).credentials()
		assert.Equal(t, "eu-west-1", c.Region)
		assert.True(t, c.UsePathStyle)
	})
}

func TestStateFileKey(t *testing.T) {
	assert.Equal(t, "cluster/dr_status_cluster.json", (&opts{key: "cluster/dr_status_cluster.json"}).stateFileKey())
	assert.Empty(t, (&opts{}).stateFileKey())

	// Provider-scoped key properties: AWS reads only the s3 key (pre-Azure
	// behavior, byte for byte); Azure reads its own key with a fallback to
	// the s3 key for pre-Azure profiles re-pointed at Azure.
	t.Run("azure reads azure key first, then the legacy s3 key", func(t *testing.T) {
		t.Cleanup(clearStandbySettings)
		config.SetStandbyS3Key("legacy/dr_status_rs0.json")

		assert.Equal(t, "legacy/dr_status_rs0.json", (&opts{provider: providerAzure}).stateFileKey())

		config.SetStandbyAzureKey("azure/dr_status_rs0.json")
		assert.Equal(t, "azure/dr_status_rs0.json", (&opts{provider: providerAzure}).stateFileKey())
		// The fallback never applies on AWS: its read path is unchanged.
		assert.Equal(t, "legacy/dr_status_rs0.json", (&opts{provider: providerAWS}).stateFileKey())
	})
}

func TestAskModeCredentials_ClearsCrossModeFields(t *testing.T) {
	t.Run("static clears a stale role ARN", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{
			authMode:  string(standby.AuthModeStaticCredentials),
			accessKey: "AKIAEXAMPLE",
			secretKey: "secret",
		}}
		c := standby.Credentials{
			AuthMode:        standby.AuthModeStaticCredentials,
			BucketName:      "bucket",
			Region:          defaultAWSRegion,
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret",
			RoleArn:         "arn:aws:iam::123456789012:role/stale",
		}
		require.NoError(t, o.askModeCredentials(&c))
		assert.Empty(t, c.RoleArn)
		require.NoError(t, c.Validate())
	})
	t.Run("assumeRole clears stale static credentials", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{
			roleARN:    "arn:aws:iam::123456789012:role/dr",
			awsProfile: "profile",
		}}
		c := standby.Credentials{
			AuthMode:        standby.AuthModeAssumeRole,
			BucketName:      "bucket",
			Region:          defaultAWSRegion,
			RoleArn:         "arn:aws:iam::123456789012:role/dr",
			AccessKeyID:     "AKIASTALE",
			SecretAccessKey: "stale",
		}
		require.NoError(t, o.askModeCredentials(&c))
		assert.Empty(t, c.AccessKeyID)
		assert.Empty(t, c.SecretAccessKey)
		require.NoError(t, c.Validate())
	})
	t.Run("credentialsChain clears all mode-specific fields", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{awsProfile: "profile"}}
		c := standby.Credentials{
			AuthMode:        standby.AuthModeCredentialsChain,
			BucketName:      "bucket",
			Region:          defaultAWSRegion,
			RoleArn:         "arn:aws:iam::123456789012:role/stale",
			AccessKeyID:     "AKIASTALE",
			SecretAccessKey: "stale",
		}
		require.NoError(t, o.askModeCredentials(&c))
		assert.Empty(t, c.RoleArn)
		assert.Empty(t, c.AccessKeyID)
		assert.Empty(t, c.SecretAccessKey)
		require.NoError(t, c.Validate())
	})
}

func TestConfigureBuilder(t *testing.T) {
	test.CmdValidator(
		t,
		ConfigureBuilder(),
		0,
		[]string{
			flag.Provider, flag.StateFileKey, flag.S3Key, flag.S3BucketName, flag.S3BucketEndpoint,
			flag.AWSRegion, flag.AWSAuthMode, flag.AWSAccessKey, flag.AWSSecretKey, flag.AWSRoleARN, flag.AWSProfile,
			flag.AzureAccountName, flag.AzureContainerName, flag.AzureAccessKey, flag.AzureEndpoint,
		},
	)
}

func TestResolvedProvider(t *testing.T) {
	t.Run("flag wins over the profile", func(t *testing.T) {
		assert.Equal(t, providerAzure, (&opts{provider: providerAzure}).resolvedProvider())
		assert.Equal(t, providerAWS, (&opts{provider: providerAWS}).resolvedProvider())
	})
	t.Run("nothing set defaults to aws", func(t *testing.T) {
		assert.Equal(t, providerAWS, (&opts{}).resolvedProvider())
	})
}

func TestAzureCredentials_FlagsWinOverEmptyProfile(t *testing.T) {
	o := &opts{
		azureAccount:   "account",
		azureContainer: "container",
		azureAccessKey: "key",
		azureEndpoint:  "http://127.0.0.1:10000/devstoreaccount1",
	}
	c := o.azureCredentials()
	assert.Equal(t, "account", c.AccountName)
	assert.Equal(t, "container", c.ContainerName)
	assert.Equal(t, "key", c.AccountKey)
	assert.Equal(t, "http://127.0.0.1:10000/devstoreaccount1", c.Endpoint)
}

func TestInitStore_RejectsUnknownProvider(t *testing.T) {
	o := &opts{provider: "gcp", key: "cluster/dr_status_rs0.json"}
	err := o.initStore(&cobra.Command{})()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider must be one of")
}

func TestAskLocation_SkipsOptionalPromptsForAWS(t *testing.T) {
	// CLOUDP-453824: for AWS S3 the endpoint is empty by design, so the
	// prompt must be skipped by flag presence, not value-emptiness. The
	// prompt would otherwise fire (and fail with EOF) in scripts.
	t.Run("explicitly passed empty endpoint is a decision, not a gap", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{bucket: "bucket", key: "k/dr.json", region: "us-east-1", endpointSet: true}}
		c := standby.Credentials{BucketName: "bucket", Region: "us-east-1"}
		require.NoError(t, o.askLocation(&c))
		assert.Empty(t, c.Endpoint)
	})
	t.Run("non-terminal stdin skips the endpoint prompt", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{bucket: "bucket", key: "k/dr.json", region: "us-east-1"}}
		c := standby.Credentials{BucketName: "bucket", Region: "us-east-1"}
		require.NoError(t, o.askLocation(&c))
		assert.Empty(t, c.Endpoint)
	})
}

func TestAskModeCredentials_SkipsProfilePromptForAWS(t *testing.T) {
	// Same flaw in askAWSProfile: an empty profile selects the default
	// chain, so it must not prompt when explicitly passed or non-interactive.
	t.Run("assumeRole with explicitly empty profile", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{roleARN: "arn:aws:iam::123456789012:role/dr", awsProfileSet: true}}
		c := standby.Credentials{AuthMode: standby.AuthModeAssumeRole, BucketName: "bucket", Region: defaultAWSRegion, RoleArn: "arn:aws:iam::123456789012:role/dr"}
		require.NoError(t, o.askModeCredentials(&c))
		assert.Empty(t, c.AWSProfile)
	})
	t.Run("credentialsChain with non-terminal stdin", func(t *testing.T) {
		o := &ConfigureOpts{opts: opts{}}
		c := standby.Credentials{AuthMode: standby.AuthModeCredentialsChain, BucketName: "bucket", Region: defaultAWSRegion}
		require.NoError(t, o.askModeCredentials(&c))
		assert.Empty(t, c.AWSProfile)
	})
}

func TestSave_ClearsOtherProviderSettings(t *testing.T) {
	// Review finding 2: switching providers must clear the previous
	// provider's settings — stale secrets on disk are still live inputs,
	// since resolvedCredentials combine flags with saved values via cmp.Or.
	t.Run("aws save clears azure settings", func(t *testing.T) {
		t.Cleanup(clearStandbySettings)
		config.SetStandbyProvider(providerAzure)
		config.SetStandbyAzureAccountName("account")
		config.SetStandbyAzureContainerName("container")
		config.SetStandbyAzureKey("azure/dr_status_rs0.json")
		config.SetStandbyAzureAccessKey("key")
		config.SetStandbyAzureEndpoint("http://127.0.0.1:10000/devstoreaccount1")

		o := &ConfigureOpts{opts: opts{key: "cluster/dr_status_rs0.json"}}
		o.save(providerAWS)

		assert.Equal(t, providerAWS, config.StandbyProvider())
		assert.Empty(t, config.StandbyAzureAccountName())
		assert.Empty(t, config.StandbyAzureContainerName())
		assert.Empty(t, config.StandbyAzureKey(), "a stale azure key would beat the s3-key fallback on a later --provider azure run")
		assert.Empty(t, config.StandbyAzureAccessKey())
		assert.Empty(t, config.StandbyAzureEndpoint())
	})
	t.Run("azure save clears aws settings", func(t *testing.T) {
		t.Cleanup(clearStandbySettings)
		config.SetStandbyProvider(providerAWS)
		config.SetStandbyAWSAccessKeyID("AKIASTALE")
		config.SetStandbyAWSSecretAccessKey("stale-secret")

		o := &ConfigureOpts{opts: opts{key: "cluster/dr_status_rs0.json", azureAccount: "a", azureContainer: "c", azureAccessKey: "k"}}
		o.save(providerAzure)

		assert.Equal(t, providerAzure, config.StandbyProvider())
		assert.Equal(t, "cluster/dr_status_rs0.json", config.StandbyAzureKey())
		assert.Empty(t, config.StandbyS3Key(), "no s3-named property may linger on an azure profile")
		assert.Empty(t, config.StandbyAWSAccessKeyID())
		assert.Empty(t, config.StandbyAWSSecretAccessKey())
	})
}

// clearStandbySettings resets every standby profile property, so the global
// in-memory viper state does not leak between tests.
func clearStandbySettings() {
	config.SetStandbyProvider("")
	config.SetStandbyS3Key("")
	config.SetStandbyAzureKey("")
	config.SetStandbyS3Bucket("")
	config.SetStandbyS3Endpoint("")
	clearAWSSettings()
	clearAzureSettings()
}

func TestConfigure_RejectsUnknownProviderBeforePrompts(t *testing.T) {
	// Review finding 3: an invalid --provider must fail validation up front,
	// not after walking the whole prompt flow (or after EOF from a prompt in
	// scripted use).
	cmd := ConfigureBuilder()
	cmd.SetArgs([]string{"--provider", "gcp"})
	var errOut bytes.Buffer
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider must be one of")
}

func TestAskAzure_PreservesProfileKeyWithoutTerminal(t *testing.T) {
	// Review finding 4: a reconfigure with the access key saved in the
	// profile must keep it — without a terminal the prompts cannot be
	// answered, and even interactively an empty Enter must not wipe the
	// loaded key.
	t.Cleanup(clearStandbySettings)
	config.SetStandbyAzureAccountName("account")
	config.SetStandbyAzureContainerName("container")
	config.SetStandbyAzureAccessKey("profile-key")

	o := &ConfigureOpts{}
	require.NoError(t, o.askAzure())
	assert.Equal(t, "profile-key", o.azureAccessKey)
}

func TestSave_ExplicitEmptyAzureEndpointClearsSaved(t *testing.T) {
	// Review finding: an explicitly passed empty --azureEndpoint is a
	// decision (migrate off Azurite to real Azure), so save() must persist
	// the empty value instead of folding the profile's saved endpoint back
	// in via cmp.Or.
	t.Cleanup(clearStandbySettings)
	config.SetStandbyAzureEndpoint("http://127.0.0.1:10000/devstoreaccount1")

	o := &ConfigureOpts{opts: opts{
		key:              "cluster/dr_status_rs0.json",
		azureAccount:     "account",
		azureContainer:   "container",
		azureAccessKey:   "key",
		azureEndpoint:    "",
		azureEndpointSet: true,
	}}
	o.save(providerAzure)

	assert.Empty(t, config.StandbyAzureEndpoint())
}

func TestResolvedProvider_FlagWinsOverProfile(t *testing.T) {
	// Gap fill: the existing precedence test only covers flag-only and the
	// aws default — set a profile value to actually exercise flag > profile.
	t.Cleanup(clearStandbySettings)
	config.SetStandbyProvider(providerAzure)
	assert.Equal(t, providerAWS, (&opts{provider: providerAWS}).resolvedProvider())
}

func TestAzureCredentials_FlagsWinOverProfile(t *testing.T) {
	// Gap fill: same precedence case for the Azure credential fields.
	t.Cleanup(clearStandbySettings)
	config.SetStandbyAzureAccountName("profile-account")
	config.SetStandbyAzureContainerName("profile-container")
	config.SetStandbyAzureAccessKey("profile-key")
	config.SetStandbyAzureEndpoint("http://profile-endpoint")

	c := (&opts{
		azureAccount:   "flag-account",
		azureContainer: "flag-container",
		azureAccessKey: "flag-key",
		azureEndpoint:  "flag-endpoint",
	}).azureCredentials()
	assert.Equal(t, "flag-account", c.AccountName)
	assert.Equal(t, "flag-container", c.ContainerName)
	assert.Equal(t, "flag-key", c.AccountKey)
	assert.Equal(t, "flag-endpoint", c.Endpoint)
}
