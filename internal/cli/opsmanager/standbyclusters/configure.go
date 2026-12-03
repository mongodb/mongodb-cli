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

package standbyclusters

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/AlecAivazis/survey/v2"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/cli"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/cli/require"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/config"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/flag"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/standby"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type ConfigureOpts struct {
	opts
	cli.OutputOpts
}

func (o *ConfigureOpts) Run(ctx context.Context) error {
	if o.OutWriter == nil {
		return fmt.Errorf("no output writer configured")
	}
	_, _ = fmt.Fprintf(o.OutWriter, `You are configuring access to the standby cluster disaster recovery (DR)
state file in blob storage (Amazon S3 or Azure Blob Storage). These settings
are stored in your mongocli profile and never touch the Ops Manager API.

`)

	if err := o.ask(); err != nil {
		return err
	}

	provider := o.resolvedProvider()
	store, err := o.newStore(ctx, o.stateFileKey())
	if err != nil {
		return err
	}

	// Smoke test: the configuration is only useful if the file is readable.
	state, _, err := store.FetchDRState(ctx)
	if err != nil {
		return fmt.Errorf("could not read the DR state file at %s: %w", store.FullPath(), err)
	}
	if state == nil {
		return fmt.Errorf("no DR state file found at %s; verify the bucket, container, and key", store.FullPath())
	}
	_, _ = fmt.Fprintf(o.OutWriter, "Verified access to %s (current state: %s).\n", store.FullPath(), state.State)

	o.save(provider)

	if err := config.Save(); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(o.OutWriter, `
Your standby cluster settings are saved in profile '%s'.
You can use [%s config set] to change these settings at a later time.
`, config.Name(), config.MongoCLI)
	return nil
}

func (o *ConfigureOpts) save(provider string) {
	config.SetStandbyProvider(provider)
	if provider == providerAzure {
		clearAWSSettings()
		creds := o.azureCredentials()
		config.SetStandbyAzureAccountName(creds.AccountName)
		config.SetStandbyAzureContainerName(creds.ContainerName)
		config.SetStandbyAzureKey(o.stateFileKey())
		config.SetStandbyAzureAccessKey(creds.AccountKey)
		config.SetStandbyAzureEndpoint(creds.Endpoint)
		return
	}
	clearAzureSettings()
	creds := o.credentials()
	config.SetStandbyS3Key(o.stateFileKey())
	config.SetStandbyS3Bucket(creds.BucketName)
	config.SetStandbyAWSRegion(creds.Region)
	config.SetStandbyAWSAuthMode(string(creds.AuthMode))
	config.SetStandbyAWSAccessKeyID(creds.AccessKeyID)
	config.SetStandbyAWSSecretAccessKey(creds.SecretAccessKey)
	config.SetStandbyAWSRoleARN(creds.RoleArn)
	config.SetStandbyAWSProfile(creds.AWSProfile)
	config.SetStandbyS3Endpoint(creds.Endpoint)
}

// clearAzureSettings removes the Azure provider's settings from the profile:
// on a switch back to AWS they would otherwise linger on disk — stale
// secrets that resolvedCredentials still pick up as live inputs when a
// command runs with --provider azure. The azure key is cleared with the
// rest: a later --provider azure run must not prefer a stale key over the
// current s3-key fallback.
func clearAzureSettings() {
	config.SetStandbyAzureAccountName("")
	config.SetStandbyAzureContainerName("")
	config.SetStandbyAzureKey("")
	config.SetStandbyAzureAccessKey("")
	config.SetStandbyAzureEndpoint("")
}

// clearAWSSettings is clearAzureSettings's AWS counterpart. Clearing the
// legacy s3 key keeps an s3-named property out of Azure profiles too.
func clearAWSSettings() {
	config.SetStandbyS3Key("")
	config.SetStandbyS3Bucket("")
	config.SetStandbyAWSRegion("")
	config.SetStandbyAWSAuthMode("")
	config.SetStandbyAWSAccessKeyID("")
	config.SetStandbyAWSSecretAccessKey("")
	config.SetStandbyAWSRoleARN("")
	config.SetStandbyAWSProfile("")
	config.SetStandbyS3Endpoint("")
}

// ask prompts for every value not already provided via flags. Profile
// settings become the prompt defaults, so Enter keeps the current value.
func (o *ConfigureOpts) ask() error {
	if err := o.askProvider(); err != nil {
		return err
	}
	if o.resolvedProvider() == providerAzure {
		return o.askAzure()
	}
	return o.askAWS()
}

// askProvider prompts for the cloud provider unless --provider was passed.
// The profile setting (or aws for first-time users) is the default. Without
// a terminal (scripted use) the default is taken without prompting, matching
// askInput's flag-or-profile-or-default precedence.
func (o *ConfigureOpts) askProvider() error {
	if o.provider != "" {
		return nil
	}
	o.provider = cmp.Or(config.StandbyProvider(), providerAWS)
	if !stdinIsTerminal() {
		return nil
	}
	return survey.AskOne(&survey.Select{
		Message: "Cloud provider hosting the DR state file:",
		Options: validProviders,
		Default: o.provider,
		Help:    "aws: Amazon S3 (bucket + AWS credentials). azure: Azure Blob Storage (storage account + container + account access key).",
	}, &o.provider)
}

// askAzure prompts for the Azure settings: storage account, DR state file
// blob name, container, account access key, and optional custom endpoint.
// Like askInput, the prompts are skipped when the value was passed as a flag
// or when stdin is not a terminal (scripted use keeps the profile values);
// and an empty answer at the access-key prompt keeps the profile-loaded key
// instead of wiping it (survey.Password has no default to pre-fill).
func (o *ConfigureOpts) askAzure() error {
	c := o.azureCredentials()
	nonTerminal := !stdinIsTerminal()

	if err := askInput(&c.AccountName, "Azure storage account name holding the DR state file (name only, no URL):", c.AccountName, o.azureAccount != "" || nonTerminal); err != nil {
		return err
	}
	key := o.stateFileKey()
	if err := askInput(&key, "DR state file blob name within the container (e.g. <clusterPrefix>/dr_status_<componentId>.json):", key, o.key != "" || nonTerminal); err != nil {
		return err
	}
	o.key = key

	if err := askInput(&c.ContainerName, "Azure Blob container name holding the DR state file (name only, no URL):", c.ContainerName, o.azureContainer != "" || nonTerminal); err != nil {
		return err
	}
	loadedKey := c.AccountKey
	if o.azureAccessKey == "" && !nonTerminal {
		if err := survey.AskOne(&survey.Password{Message: "Azure storage account access key:"}, &c.AccountKey); err != nil {
			return err
		}
		if c.AccountKey == "" {
			c.AccountKey = loadedKey
		}
	}
	if err := askInput(&c.Endpoint, "Custom Azure Blob endpoint URL (leave empty for Azure; set for Azurite and other Blob-compatible stores):", c.Endpoint, o.azureEndpoint != "" || o.azureEndpointSet || nonTerminal); err != nil {
		return err
	}

	// Write the prompted values back so azureCredentials() picks them up.
	o.azureAccount, o.azureContainer = c.AccountName, c.ContainerName
	o.azureAccessKey, o.azureEndpoint = c.AccountKey, c.Endpoint
	return nil
}

// askAWS prompts for the S3 settings: bucket, key, region, endpoint, and the
// AWS authentication mode with its mode-specific credentials.
func (o *ConfigureOpts) askAWS() error {
	c := o.rawCredentials()

	if err := o.askLocation(&c); err != nil {
		return err
	}

	if o.authMode == "" {
		if err := askAuthMode(&c); err != nil {
			return err
		}
	}

	if err := o.askModeCredentials(&c); err != nil {
		return err
	}

	// Write the prompted values back so credentials() picks them up.
	o.bucket, o.region, o.endpoint = c.BucketName, c.Region, c.Endpoint
	o.authMode = string(c.AuthMode)
	o.accessKey, o.secretKey = c.AccessKeyID, c.SecretAccessKey
	o.roleARN, o.awsProfile = c.RoleArn, c.AWSProfile
	return nil
}

// askLocation prompts for the state file location: bucket, key, region, endpoint.
func (o *ConfigureOpts) askLocation(c *standby.Credentials) error {
	if err := askInput(&c.BucketName, "S3 bucket name holding the DR state file (name only, no s3:// prefix or URL):", c.BucketName, o.bucket != ""); err != nil {
		return err
	}
	key := o.stateFileKey()
	if err := askInput(&key, "DR state file object key within the bucket (e.g. <clusterPrefix>/dr_status_<componentId>.json):", key, o.key != ""); err != nil {
		return err
	}
	o.key = key

	regionDefault := c.Region
	if regionDefault == "" {
		regionDefault = defaultAWSRegion
	}
	if err := askInput(&c.Region, "AWS region of the bucket:", regionDefault, o.region != ""); err != nil {
		return err
	}
	return askInput(&c.Endpoint, "Custom S3 endpoint URL (leave empty for AWS S3; set for MinIO and other S3-compatible stores):", c.Endpoint, o.endpoint != "" || o.endpointSet || !stdinIsTerminal())
}

func (o *ConfigureOpts) askModeCredentials(c *standby.Credentials) error {
	switch c.AuthMode {
	case standby.AuthModeStaticCredentials:
		c.RoleArn = ""
		if err := askInput(&c.AccessKeyID, "AWS access key ID:", c.AccessKeyID, o.accessKey != ""); err != nil {
			return err
		}
		if o.secretKey == "" {
			return survey.AskOne(&survey.Password{Message: "AWS secret access key:"}, &c.SecretAccessKey)
		}
	case standby.AuthModeAssumeRole:
		c.AccessKeyID, c.SecretAccessKey = "", ""
		if err := askInput(&c.RoleArn, "AWS IAM role ARN to assume:", c.RoleArn, o.roleARN != ""); err != nil {
			return err
		}
		return askAWSProfile(c, o.awsProfile != "" || o.awsProfileSet || !stdinIsTerminal())
	case standby.AuthModeCredentialsChain:
		c.AccessKeyID, c.SecretAccessKey, c.RoleArn = "", "", ""
		return askAWSProfile(c, o.awsProfile != "" || o.awsProfileSet || !stdinIsTerminal())
	}
	return nil
}

func askAWSProfile(c *standby.Credentials, skip bool) error {
	if skip {
		return nil
	}
	return survey.AskOne(&survey.Input{
		Message: "AWS profile to use (leave empty for the default chain, use an AWS SSO profile name after 'aws sso login'):",
		Default: c.AWSProfile,
	}, &c.AWSProfile)
}

func askAuthMode(c *standby.Credentials) error {
	modes := make([]string, 0, len(standby.ValidAuthModes()))
	for _, m := range standby.ValidAuthModes() {
		modes = append(modes, string(m))
	}
	answer := string(c.AuthMode)
	if answer == "" {
		answer = string(standby.AuthModeCredentialsChain)
	}
	if err := survey.AskOne(&survey.Select{
		Message: "AWS authentication mode:",
		Options: modes,
		Default: answer,
		Help:    "staticCredentials: access key + secret key. assumeRole: IAM role ARN over ambient credentials. credentialsChain: AWS SDK default chain — environment variables, ~/.aws, instance profile, or AWS SSO after 'aws sso login'.",
	}, &answer); err != nil {
		return err
	}
	c.AuthMode = standby.AuthMode(answer)
	return nil
}

// askInput prompts with an optional default. Skipped when the value was
// passed as a flag (scripted/non-interactive use).
func askInput(target *string, message, defaultValue string, skip bool) error {
	if skip {
		return nil
	}
	return survey.AskOne(&survey.Input{Message: message, Default: defaultValue}, target)
}

// stdinIsTerminal reports whether a prompt could be answered. Uses
// term.IsTerminal (ioctl): /dev/null — go test's stdin — is a character
// device but not a terminal.
func stdinIsTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// mongocli ops-manager standby-clusters configure.
func ConfigureBuilder() *cobra.Command {
	o := &ConfigureOpts{}
	cmd := &cobra.Command{
		Use:   "configure",
		Short: "Configure access to the disaster recovery state file of your standby cluster.",
		Long: `Guides you through setting up access to the standby cluster disaster
recovery (DR) state file in blob storage: Amazon S3 (the default) or Azure
Blob Storage.

For S3 you configure the bucket, object key, region, and AWS credentials:
static AWS access keys, IAM role assumption, or the default AWS credentials
chain (environment variables, ~/.aws, instance profiles, and AWS SSO after
'aws sso login').

For Azure you configure the storage account, container, object key, and the
storage account access key.

The settings are stored in your mongocli profile. All values can also be
provided as flags or MCLI_* environment variables for scripted setup.`,
		Example: `  # Configure access to the DR state file interactively:
  mongocli ops-manager standby-clusters configure

  # Configure with static AWS credentials, no prompts:
  mongocli ops-manager standby-clusters configure \
    --s3BucketName my-dr-bucket \
    --stateFileKey my-cluster/dr_status_my-cluster.json \
    --awsRegion us-east-1 \
    --awsAuthMode staticCredentials \
    --awsAccessKey AKIA... --awsSecretKey ...

  # Configure for Azure Blob Storage, no prompts:
  mongocli ops-manager standby-clusters configure \
    --provider azure \
    --azureAccountName mydraccount \
    --azureContainerName my-dr-container \
    --azureAccessKey ... \
    --stateFileKey my-cluster/dr_status_my-cluster.json`,
		Args: require.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			o.OutWriter = cmd.OutOrStdout()
			// An explicitly passed empty value is a decision (AWS S3 has no
			// custom endpoint; an empty profile selects the default chain;
			// Azure has no custom endpoint).
			o.endpointSet = cmd.Flags().Changed(flag.S3BucketEndpoint)
			o.awsProfileSet = cmd.Flags().Changed(flag.AWSProfile)
			o.azureEndpointSet = cmd.Flags().Changed(flag.AzureEndpoint)
			// Reject an unknown provider before any prompt runs: an
			// interactive run would otherwise walk the whole AWS or Azure
			// question tree before the failure surfaces in Run's switch.
			if p := o.resolvedProvider(); !slices.Contains(validProviders, p) {
				return fmt.Errorf("provider must be one of %v, got %q", validProviders, p)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.Run(cmd.Context())
		},
	}

	addSharedFlags(cmd, &o.opts)

	return cmd
}
