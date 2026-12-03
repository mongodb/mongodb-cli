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
	"errors"
	"fmt"

	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/cli"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/config"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/flag"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/standby"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/usage"
	"github.com/spf13/cobra"
)

const (
	// Resource name of this command subtree.
	Use              = "standby-clusters"
	defaultAWSRegion = "us-east-1"

	// Cloud providers hosting the DR state file.
	providerAWS   = "aws"
	providerAzure = "azure"
)

// validProviders is both the configure prompt's option list and the set
// initStore accepts. Explicit, never inferred: in a break-glass failover tool
// a guessed provider is worse than an error.
var validProviders = []string{providerAWS, providerAzure}

// errMissingStateFileKey is provider-neutral: the key flag is --stateFileKey,
// with --s3Key kept as a deprecated alias.
var errMissingStateFileKey = errors.New("no DR state file configured. Set it with 'mongocli ops-manager standby-clusters configure' or pass --stateFileKey")

func Builder() *cobra.Command {
	cmd := &cobra.Command{
		Use:     Use,
		Aliases: []string{"standbyClusters", "sc"},
		Short:   "Manage standby cluster disaster recovery without Ops Manager.",
		Long: `These commands read and write the standby cluster disaster recovery (DR)
state file directly in blob storage — Amazon S3 (the default) or Azure Blob
Storage. They don't use the Ops Manager API, so they remain available when
Ops Manager is unreachable.

Run 'mongocli ops-manager standby-clusters configure' first to set up access
to the DR state file of your standby cluster.`,
	}

	cmd.AddCommand(
		ConfigureBuilder(),
		DescribeBuilder(),
		FailoverBuilder(),
		LagBuilder(),
	)

	return cmd
}

type opts struct {
	cli.GlobalOpts

	provider       string
	key            string
	bucket         string
	region         string
	authMode       string
	accessKey      string
	secretKey      string
	roleARN        string
	awsProfile     string
	endpoint       string
	azureAccount   string
	azureContainer string
	azureAccessKey string
	azureEndpoint  string

	// endpointSet, awsProfileSet, and azureEndpointSet record whether the
	// flags were passed explicitly: empty is a valid answer (default S3
	// endpoint; default AWS credentials chain; default Azure endpoint), so
	// prompting and resolution are decided by Flags().Changed(), not
	// value-emptiness.
	endpointSet      bool
	awsProfileSet    bool
	azureEndpointSet bool

	store standby.StateStore
}

// resolvedProvider returns the effective provider: flag, then profile, then
// the aws default that keeps pre-Azure profiles and scripts working unchanged.
func (o *opts) resolvedProvider() string {
	return cmp.Or(o.provider, config.StandbyProvider(), providerAWS)
}

// azureCredentials resolves the effective Azure credentials from flags and profile.
// An explicitly passed empty --azureEndpoint wins over the profile: dropping a
// custom endpoint (e.g. migrating off Azurite) must be expressible.
func (o *opts) azureCredentials() standby.AzureCredentials {
	return standby.AzureCredentials{
		AccountName:   cmp.Or(o.azureAccount, config.StandbyAzureAccountName()),
		AccountKey:    cmp.Or(o.azureAccessKey, config.StandbyAzureAccessKey()),
		ContainerName: cmp.Or(o.azureContainer, config.StandbyAzureContainerName()),
		Endpoint:      o.azureEndpointValue(),
	}
}

// azureEndpointValue resolves the Azure endpoint: a non-empty flag wins, an
// explicitly passed empty flag is a decision that clears the profile value
// (e.g. migrating off Azurite), and otherwise the profile applies.
func (o *opts) azureEndpointValue() string {
	if o.azureEndpointSet && o.azureEndpoint == "" {
		return ""
	}
	return cmp.Or(o.azureEndpoint, config.StandbyAzureEndpoint())
}

func (o *opts) rawCredentials() standby.Credentials {
	return standby.Credentials{
		AuthMode:        standby.AuthMode(cmp.Or(o.authMode, config.StandbyAWSAuthMode())),
		RoleArn:         cmp.Or(o.roleARN, config.StandbyAWSRoleARN()),
		AccessKeyID:     cmp.Or(o.accessKey, config.StandbyAWSAccessKeyID()),
		SecretAccessKey: cmp.Or(o.secretKey, config.StandbyAWSSecretAccessKey()),
		BucketName:      cmp.Or(o.bucket, config.StandbyS3Bucket()),
		Region:          cmp.Or(o.region, config.StandbyAWSRegion()),
		AWSProfile:      cmp.Or(o.awsProfile, config.StandbyAWSProfile()),
		Endpoint:        o.s3EndpointValue(),
	}
}

// credentials resolves the effective AWS credentials from flags and profile.
func (o *opts) credentials() standby.Credentials {
	c := o.rawCredentials()
	// Same inference as the agent: role ARN set -> assumeRole, access key set
	// -> staticCredentials, otherwise the default AWS credentials chain.
	if c.AuthMode == "" {
		switch {
		case c.RoleArn != "":
			c.AuthMode = standby.AuthModeAssumeRole
		case c.AccessKeyID != "":
			c.AuthMode = standby.AuthModeStaticCredentials
		default:
			c.AuthMode = standby.AuthModeCredentialsChain
		}
	}
	if c.Region == "" {
		c.Region = defaultAWSRegion
	}
	c.UsePathStyle = c.Endpoint != ""
	return c
}

// s3EndpointValue is azureEndpointValue's S3 counterpart.
func (o *opts) s3EndpointValue() string {
	if o.endpointSet && o.endpoint == "" {
		return ""
	}
	return cmp.Or(o.endpoint, config.StandbyS3Endpoint())
}

// stateFileKey resolves the DR state file object key: provider-scoped like
// every other standby setting. Azure reads its own property with a fallback
// to the legacy s3 key (a pre-Azure profile re-pointed at Azure without
// reconfiguring); AWS reads only the s3 key, byte-for-byte the pre-Azure
// behavior.
func (o *opts) stateFileKey() string {
	if o.resolvedProvider() == providerAzure {
		return cmp.Or(o.key, config.StandbyAzureKey(), config.StandbyS3Key())
	}
	return cmp.Or(o.key, config.StandbyS3Key())
}

// newStore builds the provider-appropriate state store from the resolved
// provider and credentials — the single switch both configure's smoke test
// and the read/write commands share.
func (o *opts) newStore(ctx context.Context, key string) (standby.StateStore, error) {
	switch o.resolvedProvider() {
	case providerAWS:
		creds := o.credentials()
		if err := creds.Validate(); err != nil {
			return nil, err
		}
		s3Store, err := standby.NewS3StateStore(ctx, creds, key)
		if err != nil {
			return nil, fmt.Errorf("%w (fix with 'mongocli ops-manager standby-clusters configure' or the --s3*/--aws* flags)", err)
		}
		return s3Store, nil
	case providerAzure:
		creds := o.azureCredentials()
		if err := creds.Validate(); err != nil {
			return nil, err
		}
		azureStore, err := standby.NewAzureStateStore(ctx, creds, key)
		if err != nil {
			return nil, fmt.Errorf("%w (fix with 'mongocli ops-manager standby-clusters configure' or the --azure* flags)", err)
		}
		return azureStore, nil
	default:
		return nil, fmt.Errorf("provider must be one of %v, got %q", validProviders, o.resolvedProvider())
	}
}

// initStore builds the provider-appropriate state store from the resolved
// provider and credentials. Used as a PreRunE step by the commands that talk
// to the DR state file. It takes the command (not a bare context) so the
// explicit-empty-flag semantics can be recorded for every subcommand.
func (o *opts) initStore(cmd *cobra.Command) func() error {
	return func() error {
		o.recordFlagPresence(cmd)
		key := o.stateFileKey()
		if key == "" {
			return errMissingStateFileKey
		}
		store, err := o.newStore(cmd.Context(), key)
		if err != nil {
			return err
		}
		o.store = store
		return nil
	}
}

// recordFlagPresence notes which optional-value flags were passed explicitly,
// so empty values can win over saved profile settings (see the set fields on
// opts).
func (o *opts) recordFlagPresence(cmd *cobra.Command) {
	o.endpointSet = cmd.Flags().Changed(flag.S3BucketEndpoint)
	o.awsProfileSet = cmd.Flags().Changed(flag.AWSProfile)
	o.azureEndpointSet = cmd.Flags().Changed(flag.AzureEndpoint)
}

func addSharedFlags(cmd *cobra.Command, o *opts) {
	cmd.Flags().StringVar(&o.provider, flag.Provider, "", usage.StandbyProvider)
	cmd.Flags().StringVar(&o.key, flag.StateFileKey, "", usage.StandbyStateFileKey)
	cmd.Flags().StringVar(&o.bucket, flag.S3BucketName, "", usage.StandbyS3BucketName)
	cmd.Flags().StringVar(&o.region, flag.AWSRegion, "", usage.StandbyAWSRegion)
	cmd.Flags().StringVar(&o.authMode, flag.AWSAuthMode, "", usage.StandbyAWSAuthMode)
	cmd.Flags().StringVar(&o.accessKey, flag.AWSAccessKey, "", usage.AWSAccessKey)
	cmd.Flags().StringVar(&o.secretKey, flag.AWSSecretKey, "", usage.AWSSecretKey)
	cmd.Flags().StringVar(&o.roleARN, flag.AWSRoleARN, "", usage.StandbyAWSRoleARN)
	cmd.Flags().StringVar(&o.awsProfile, flag.AWSProfile, "", usage.StandbyAWSProfile)
	cmd.Flags().StringVar(&o.endpoint, flag.S3BucketEndpoint, "", usage.StandbyS3Endpoint)
	cmd.Flags().StringVar(&o.azureAccount, flag.AzureAccountName, "", usage.StandbyAzureAccountName)
	cmd.Flags().StringVar(&o.azureContainer, flag.AzureContainerName, "", usage.StandbyAzureContainerName)
	cmd.Flags().StringVar(&o.azureAccessKey, flag.AzureAccessKey, "", usage.StandbyAzureAccessKey)
	cmd.Flags().StringVar(&o.azureEndpoint, flag.AzureEndpoint, "", usage.StandbyAzureEndpoint)

	// --s3Key predates the --stateFileKey rename; keep it as a deprecated
	// alias so existing scripts keep working. Both bind to the same field.
	cmd.Flags().StringVar(&o.key, flag.S3Key, "", usage.StandbyS3Key)
	_ = cmd.Flags().MarkDeprecated(flag.S3Key, "use --stateFileKey instead")
}
