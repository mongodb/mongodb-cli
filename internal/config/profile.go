// Copyright 2020 MongoDB Inc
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

package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/search"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/version"
	"github.com/pelletier/go-toml"
	"github.com/spf13/afero"
	"github.com/spf13/viper"
	"go.mongodb.org/atlas/auth"
)

//go:generate mockgen -destination=../mocks/mock_profile.go -package=mocks github.com/mongodb/mongodb-cli/mongocli/v2/internal/config SetSaver

const (
	MongoCLIEnvPrefix            = "MCLI"          // MongoCLIEnvPrefix prefix for MongoCLI ENV variables
	DefaultProfile               = "default"       // DefaultProfile default
	CloudManagerService          = "cloud-manager" // CloudManagerService settings when using CLoud Manager API
	OpsManagerService            = "ops-manager"   // OpsManagerService settings when using Ops Manager API
	JSON                         = "json"          // JSON output format as json
	projectID                    = "project_id"
	orgID                        = "org_id"
	configType                   = "toml"
	service                      = "service"
	publicAPIKey                 = "public_api_key"
	privateAPIKey                = "private_api_key"
	AccessTokenField             = "access_token"
	RefreshTokenField            = "refresh_token"
	ClientIDField                = "client_id"
	OpsManagerURLField           = "ops_manager_url"
	baseURL                      = "base_url"
	opsManagerCACertificate      = "ops_manager_ca_certificate"
	opsManagerSkipVerify         = "ops_manager_skip_verify"
	opsManagerVersionManifestURL = "ops_manager_version_manifest_url"
	output                       = "output"
	fileFlags                    = os.O_CREATE | os.O_TRUNC | os.O_WRONLY
	configPerm                   = 0600
	defaultPermissions           = 0700
	skipUpdateCheck              = "skip_update_check"
	MongoCLI                     = "mongocli"
	// Standby Clusters settings. These commands talk to blob storage directly
	// (Amazon S3 or Azure Blob Storage, selected by standby_clusters_provider),
	// not to the Ops Manager API, so they use their own set of keys. The DR
	// state file key is provider-scoped like the rest: AWS keeps the
	// legacy-named standby_clusters_s3_key (every pre-Azure profile and
	// automation already writes it — renaming storage would break them), and
	// Azure gets standby_clusters_azure_key. An Azure read falls back to the
	// s3 key so a pre-Azure profile re-pointed at Azure without reconfiguring
	// still works.
	standbyProvider           = "standby_clusters_provider"
	standbyAzureKey           = "standby_clusters_azure_key"
	standbyS3Bucket           = "standby_clusters_s3_bucket"
	standbyS3Key              = "standby_clusters_s3_key"
	standbyS3Endpoint         = "standby_clusters_s3_endpoint"
	standbyAWSRegion          = "standby_clusters_aws_region"
	standbyAWSAuthMode        = "standby_clusters_aws_auth_mode"
	standbyAWSAccessKeyID     = "standby_clusters_aws_access_key_id"
	standbyAWSSecretAccessKey = "standby_clusters_aws_secret_access_key"
	standbyAWSRoleARN         = "standby_clusters_aws_role_arn"
	standbyAWSProfile         = "standby_clusters_aws_profile"
	standbyAzureAccountName   = "standby_clusters_azure_account_name"
	standbyAzureContainerName = "standby_clusters_azure_container_name"
	standbyAzureAccessKey     = "standby_clusters_azure_access_key"
	standbyAzureEndpoint      = "standby_clusters_azure_endpoint"
)

var (
	UserAgent      = fmt.Sprintf("%s/%s (%s;%s)", MongoCLI, version.Version, runtime.GOOS, runtime.GOARCH)
	defaultProfile = newProfile()
)

type Setter interface {
	Set(string, any)
}

type GlobalSetter interface {
	SetGlobal(string, any)
}

type Saver interface {
	Save() error
}

type SetSaver interface {
	Setter
	Saver
	GlobalSetter
}

type Profile struct {
	name      string
	configDir string
	fs        afero.Fs
	err       error
}

func Properties() []string {
	return []string{
		projectID,
		orgID,
		service,
		publicAPIKey,
		privateAPIKey,
		output,
		OpsManagerURLField,
		baseURL,
		opsManagerCACertificate,
		opsManagerSkipVerify,
		skipUpdateCheck,
		AccessTokenField,
		RefreshTokenField,
		standbyAzureKey,
		standbyProvider,
		standbyS3Bucket,
		standbyS3Key,
		standbyS3Endpoint,
		standbyAWSRegion,
		standbyAWSAuthMode,
		standbyAWSAccessKeyID,
		standbyAWSSecretAccessKey,
		standbyAWSRoleARN,
		standbyAWSProfile,
		standbyAzureAccountName,
		standbyAzureContainerName,
		standbyAzureAccessKey,
		standbyAzureEndpoint,
	}
}

func BooleanProperties() []string {
	return []string{
		skipUpdateCheck,
	}
}

func GlobalProperties() []string {
	return []string{
		skipUpdateCheck,
	}
}

func IsTrue(s string) bool {
	return search.StringInSlice([]string{"t", "T", "true", "True", "TRUE", "y", "Y", "yes", "Yes", "YES", "1"}, s)
}

func Default() *Profile {
	return defaultProfile
}

// List returns the names of available profiles.
func List() []string {
	m := viper.AllSettings()

	keys := make([]string, 0, len(m))
	for k := range m {
		if !search.StringInSlice(Properties(), k) {
			keys = append(keys, k)
		}
	}
	// keys in maps are non-deterministic, trying to give users a consistent output
	sort.Strings(keys)
	return keys
}

// Exists returns true if there are any set settings for the profile name.
func Exists(name string) bool {
	return search.StringInSlice(List(), name)
}

func newProfile() *Profile {
	configDir, err := CLIConfigHome()
	np := &Profile{
		name:      DefaultProfile,
		configDir: configDir,
		fs:        afero.NewOsFs(),
		err:       err,
	}
	return np
}

func Name() string { return Default().Name() }
func (p *Profile) Name() string {
	return p.name
}

var ErrProfileNameHasDots = errors.New("profile should not contain '.'")

func validateName(name string) error {
	if strings.Contains(name, ".") {
		return fmt.Errorf("%w: %q", ErrProfileNameHasDots, name)
	}

	return nil
}

func SetName(name string) error { return Default().SetName(name) }
func (p *Profile) SetName(name string) error {
	if err := validateName(name); err != nil {
		return err
	}

	p.name = strings.ToLower(name)

	return nil
}

func Set(name string, value any) { Default().Set(name, value) }
func (p *Profile) Set(name string, value any) {
	settings := viper.GetStringMap(p.Name())
	settings[name] = value
	viper.Set(p.name, settings)
}

func SetGlobal(name string, value any) { viper.Set(name, value) }
func (*Profile) SetGlobal(name string, value any) {
	SetGlobal(name, value)
}

func Get(name string) any { return Default().Get(name) }
func (p *Profile) Get(name string) any {
	if viper.IsSet(name) && viper.Get(name) != "" {
		return viper.Get(name)
	}
	settings := viper.GetStringMap(p.Name())
	return settings[name]
}

func GetString(name string) string { return Default().GetString(name) }
func (p *Profile) GetString(name string) string {
	value := p.Get(name)
	if value == nil {
		return ""
	}
	return value.(string)
}

func GetBool(name string) bool { return Default().GetBool(name) }
func (p *Profile) GetBool(name string) bool {
	return p.GetBoolWithDefault(name, false)
}
func (p *Profile) GetBoolWithDefault(name string, defaultValue bool) bool {
	value := p.Get(name)
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return IsTrue(v)
	default:
		return defaultValue
	}
}

// Service get configured service.
func Service() string { return Default().Service() }
func (p *Profile) Service() string {
	if viper.IsSet(service) {
		return viper.GetString(service)
	}

	settings := viper.GetStringMapString(p.Name())
	return settings[service]
}

func IsCloud() bool {
	profile := Default()
	return profile.Service() != OpsManagerService && profile.Service() != CloudManagerService
}

// SetService set configured service.
func SetService(v string) { Default().SetService(v) }
func (p *Profile) SetService(v string) {
	p.Set(service, v)
}

// PublicAPIKey get configured public api key.
func PublicAPIKey() string { return Default().PublicAPIKey() }
func (p *Profile) PublicAPIKey() string {
	return p.GetString(publicAPIKey)
}

// SetPublicAPIKey set configured publicAPIKey.
func SetPublicAPIKey(v string) { Default().SetPublicAPIKey(v) }
func (p *Profile) SetPublicAPIKey(v string) {
	p.Set(publicAPIKey, v)
}

// PrivateAPIKey get configured private api key.
func PrivateAPIKey() string { return Default().PrivateAPIKey() }
func (p *Profile) PrivateAPIKey() string {
	return p.GetString(privateAPIKey)
}

// SetPrivateAPIKey set configured private api key.
func SetPrivateAPIKey(v string) { Default().SetPrivateAPIKey(v) }
func (p *Profile) SetPrivateAPIKey(v string) {
	p.Set(privateAPIKey, v)
}

// AccessToken get configured access token.
func AccessToken() string { return Default().AccessToken() }
func (p *Profile) AccessToken() string {
	return p.GetString(AccessTokenField)
}

// SetAccessToken set configured access token.
func SetAccessToken(v string) { Default().SetAccessToken(v) }
func (p *Profile) SetAccessToken(v string) {
	p.Set(AccessTokenField, v)
}

// RefreshToken get configured refresh token.
func RefreshToken() string { return Default().RefreshToken() }
func (p *Profile) RefreshToken() string {
	return p.GetString(RefreshTokenField)
}

// SetRefreshToken set configured refresh token.
func SetRefreshToken(v string) { Default().SetRefreshToken(v) }
func (p *Profile) SetRefreshToken(v string) {
	p.Set(RefreshTokenField, v)
}

type AuthMechanism int

const (
	APIKeys AuthMechanism = iota

	OAuth
	NotLoggedIn
)

// AuthType returns the type of authentication used in the profile.
func AuthType() AuthMechanism { return Default().AuthType() }
func (p *Profile) AuthType() AuthMechanism {
	if p.PublicAPIKey() != "" && p.PrivateAPIKey() != "" {
		return APIKeys
	}
	if p.AccessToken() != "" {
		return OAuth
	}
	return NotLoggedIn
}

// Token gets configured auth.Token.
func Token() (*auth.Token, error) { return Default().Token() }
func (p *Profile) Token() (*auth.Token, error) {
	if p.AccessToken() == "" || p.RefreshToken() == "" {
		return nil, nil
	}
	c, err := p.tokenClaims()
	if err != nil {
		return nil, err
	}
	var e time.Time
	if c.ExpiresAt != nil {
		e = c.ExpiresAt.Time
	}
	t := &auth.Token{
		AccessToken:  p.AccessToken(),
		RefreshToken: p.RefreshToken(),
		TokenType:    "Bearer",
		Expiry:       e,
	}
	return t, nil
}

// AccessTokenSubject will return the encoded subject in a JWT.
// This method won't verify the token signature, it's only safe to use to get the token claims.
func AccessTokenSubject() (string, error) { return Default().AccessTokenSubject() }
func (p *Profile) AccessTokenSubject() (string, error) {
	c, err := p.tokenClaims()
	if err != nil {
		return "", err
	}
	return c.Subject, err
}

func (p *Profile) tokenClaims() (jwt.RegisteredClaims, error) {
	c := jwt.RegisteredClaims{}
	// ParseUnverified is ok here, only want to make sure is a JWT and to get the claims for a Subject
	_, _, err := new(jwt.Parser).ParseUnverified(p.AccessToken(), &c)
	return c, err
}

// OpsManagerURL get configured ops manager base url.
func OpsManagerURL() string { return Default().OpsManagerURL() }
func (p *Profile) OpsManagerURL() string {
	return p.GetString(OpsManagerURLField)
}

// SetOpsManagerURL set configured ops manager base url.
func SetOpsManagerURL(v string) { Default().SetOpsManagerURL(v) }
func (p *Profile) SetOpsManagerURL(v string) {
	p.Set(OpsManagerURLField, v)
}

// OpsManagerCACertificate get configured ops manager CA certificate location.
func OpsManagerCACertificate() string { return Default().OpsManagerCACertificate() }
func (p *Profile) OpsManagerCACertificate() string {
	return p.GetString(opsManagerCACertificate)
}

// OpsManagerSkipVerify get configured if transport should skip CA verification.
func OpsManagerSkipVerify() string { return Default().OpsManagerSkipVerify() }
func (p *Profile) OpsManagerSkipVerify() string {
	return p.GetString(opsManagerSkipVerify)
}

// OpsManagerVersionManifestURL get configured ops manager version manifest base url.
func OpsManagerVersionManifestURL() string { return Default().OpsManagerVersionManifestURL() }
func (p *Profile) OpsManagerVersionManifestURL() string {
	return p.GetString(opsManagerVersionManifestURL)
}

// ProjectID get configured project ID.
func ProjectID() string { return Default().ProjectID() }
func (p *Profile) ProjectID() string {
	return p.GetString(projectID)
}

// SetProjectID sets the global project ID.
func SetProjectID(v string) { Default().SetProjectID(v) }
func (p *Profile) SetProjectID(v string) {
	p.Set(projectID, v)
}

// OrgID get configured organization ID.
func OrgID() string { return Default().OrgID() }
func (p *Profile) OrgID() string {
	return p.GetString(orgID)
}

// SetOrgID sets the global organization ID.
func SetOrgID(v string) { Default().SetOrgID(v) }
func (p *Profile) SetOrgID(v string) {
	p.Set(orgID, v)
}

// SkipUpdateCheck get the global skip update check.
func SkipUpdateCheck() bool { return Default().SkipUpdateCheck() }
func (p *Profile) SkipUpdateCheck() bool {
	return p.GetBool(skipUpdateCheck)
}

// SetSkipUpdateCheck sets the global skip update check.
func SetSkipUpdateCheck(v bool) { Default().SetSkipUpdateCheck(v) }
func (*Profile) SetSkipUpdateCheck(v bool) {
	SetGlobal(skipUpdateCheck, v)
}

// Output get configured output format.
func Output() string { return Default().Output() }
func (p *Profile) Output() string {
	return p.GetString(output)
}

// SetOutput sets the global output format.
func SetOutput(v string) { Default().SetOutput(v) }
func (p *Profile) SetOutput(v string) {
	p.Set(output, v)
}

// ClientID get configured output format.
func ClientID() string { return Default().ClientID() }
func (p *Profile) ClientID() string {
	return p.GetString(ClientIDField)
}

// StandbyS3Bucket gets the S3 bucket holding the standby-clusters DR state file.
func StandbyS3Bucket() string { return Default().StandbyS3Bucket() }
func (p *Profile) StandbyS3Bucket() string {
	return p.GetString(standbyS3Bucket)
}

// SetStandbyS3Bucket sets the S3 bucket holding the standby-clusters DR state file.
func SetStandbyS3Bucket(v string) { Default().SetStandbyS3Bucket(v) }
func (p *Profile) SetStandbyS3Bucket(v string) {
	p.Set(standbyS3Bucket, v)
}

// StandbyS3Key gets the object key of the standby-clusters DR state file:
// the property the AWS side reads (and the fallback the Azure side keeps
// for pre-Azure profiles).
func StandbyS3Key() string { return Default().StandbyS3Key() }
func (p *Profile) StandbyS3Key() string {
	return p.GetString(standbyS3Key)
}

// SetStandbyS3Key sets the object key of the standby-clusters DR state file
// in the legacy-named standby_clusters_s3_key property.
func SetStandbyS3Key(v string) { Default().SetStandbyS3Key(v) }
func (p *Profile) SetStandbyS3Key(v string) {
	p.Set(standbyS3Key, v)
}

// StandbyAzureKey gets the object key of the standby-clusters DR state file
// in the Azure Blob container: the property the Azure side reads and writes.
func StandbyAzureKey() string { return Default().StandbyAzureKey() }
func (p *Profile) StandbyAzureKey() string {
	return p.GetString(standbyAzureKey)
}

// SetStandbyAzureKey sets the object key of the standby-clusters DR state
// file in the standby_clusters_azure_key property.
func SetStandbyAzureKey(v string) { Default().SetStandbyAzureKey(v) }
func (p *Profile) SetStandbyAzureKey(v string) {
	p.Set(standbyAzureKey, v)
}

// StandbyS3Endpoint gets the custom S3 endpoint for S3-compatible stores.
func StandbyS3Endpoint() string { return Default().StandbyS3Endpoint() }
func (p *Profile) StandbyS3Endpoint() string {
	return p.GetString(standbyS3Endpoint)
}

// SetStandbyS3Endpoint sets the custom S3 endpoint for S3-compatible stores.
func SetStandbyS3Endpoint(v string) { Default().SetStandbyS3Endpoint(v) }
func (p *Profile) SetStandbyS3Endpoint(v string) {
	p.Set(standbyS3Endpoint, v)
}

// StandbyAWSRegion gets the AWS region of the standby-clusters S3 bucket.
func StandbyAWSRegion() string { return Default().StandbyAWSRegion() }
func (p *Profile) StandbyAWSRegion() string {
	return p.GetString(standbyAWSRegion)
}

// SetStandbyAWSRegion sets the AWS region of the standby-clusters S3 bucket.
func SetStandbyAWSRegion(v string) { Default().SetStandbyAWSRegion(v) }
func (p *Profile) SetStandbyAWSRegion(v string) {
	p.Set(standbyAWSRegion, v)
}

// StandbyAWSAuthMode gets the AWS authentication mode for standby-clusters commands.
func StandbyAWSAuthMode() string { return Default().StandbyAWSAuthMode() }
func (p *Profile) StandbyAWSAuthMode() string {
	return p.GetString(standbyAWSAuthMode)
}

// SetStandbyAWSAuthMode sets the AWS authentication mode for standby-clusters commands.
func SetStandbyAWSAuthMode(v string) { Default().SetStandbyAWSAuthMode(v) }
func (p *Profile) SetStandbyAWSAuthMode(v string) {
	p.Set(standbyAWSAuthMode, v)
}

// StandbyAWSAccessKeyID gets the AWS access key ID for standby-clusters commands.
func StandbyAWSAccessKeyID() string { return Default().StandbyAWSAccessKeyID() }
func (p *Profile) StandbyAWSAccessKeyID() string {
	return p.GetString(standbyAWSAccessKeyID)
}

// SetStandbyAWSAccessKeyID sets the AWS access key ID for standby-clusters commands.
func SetStandbyAWSAccessKeyID(v string) { Default().SetStandbyAWSAccessKeyID(v) }
func (p *Profile) SetStandbyAWSAccessKeyID(v string) {
	p.Set(standbyAWSAccessKeyID, v)
}

// StandbyAWSSecretAccessKey gets the AWS secret access key for standby-clusters commands.
func StandbyAWSSecretAccessKey() string { return Default().StandbyAWSSecretAccessKey() }
func (p *Profile) StandbyAWSSecretAccessKey() string {
	return p.GetString(standbyAWSSecretAccessKey)
}

// SetStandbyAWSSecretAccessKey sets the AWS secret access key for standby-clusters commands.
func SetStandbyAWSSecretAccessKey(v string) { Default().SetStandbyAWSSecretAccessKey(v) }
func (p *Profile) SetStandbyAWSSecretAccessKey(v string) {
	p.Set(standbyAWSSecretAccessKey, v)
}

// StandbyAWSRoleARN gets the AWS role ARN to assume for standby-clusters commands.
func StandbyAWSRoleARN() string { return Default().StandbyAWSRoleARN() }
func (p *Profile) StandbyAWSRoleARN() string {
	return p.GetString(standbyAWSRoleARN)
}

// SetStandbyAWSRoleARN sets the AWS role ARN to assume for standby-clusters commands.
func SetStandbyAWSRoleARN(v string) { Default().SetStandbyAWSRoleARN(v) }
func (p *Profile) SetStandbyAWSRoleARN(v string) {
	p.Set(standbyAWSRoleARN, v)
}

// StandbyAWSProfile gets the named AWS profile used with the default credentials chain.
func StandbyAWSProfile() string { return Default().StandbyAWSProfile() }
func (p *Profile) StandbyAWSProfile() string {
	return p.GetString(standbyAWSProfile)
}

// SetStandbyAWSProfile sets the named AWS profile used with the default credentials chain.
func SetStandbyAWSProfile(v string) { Default().SetStandbyAWSProfile(v) }
func (p *Profile) SetStandbyAWSProfile(v string) {
	p.Set(standbyAWSProfile, v)
}

// StandbyProvider gets the cloud provider hosting the standby-clusters DR state
// file: "aws" (S3, the default) or "azure" (Blob Storage).
func StandbyProvider() string { return Default().StandbyProvider() }
func (p *Profile) StandbyProvider() string {
	return p.GetString(standbyProvider)
}

// SetStandbyProvider sets the cloud provider hosting the standby-clusters DR state file.
func SetStandbyProvider(v string) { Default().SetStandbyProvider(v) }
func (p *Profile) SetStandbyProvider(v string) {
	p.Set(standbyProvider, v)
}

// StandbyAzureAccountName gets the Azure storage account holding the standby-clusters DR state file.
func StandbyAzureAccountName() string { return Default().StandbyAzureAccountName() }
func (p *Profile) StandbyAzureAccountName() string {
	return p.GetString(standbyAzureAccountName)
}

// SetStandbyAzureAccountName sets the Azure storage account holding the standby-clusters DR state file.
func SetStandbyAzureAccountName(v string) { Default().SetStandbyAzureAccountName(v) }
func (p *Profile) SetStandbyAzureAccountName(v string) {
	p.Set(standbyAzureAccountName, v)
}

// StandbyAzureContainerName gets the Azure Blob container holding the standby-clusters DR state file.
func StandbyAzureContainerName() string { return Default().StandbyAzureContainerName() }
func (p *Profile) StandbyAzureContainerName() string {
	return p.GetString(standbyAzureContainerName)
}

// SetStandbyAzureContainerName sets the Azure Blob container holding the standby-clusters DR state file.
func SetStandbyAzureContainerName(v string) { Default().SetStandbyAzureContainerName(v) }
func (p *Profile) SetStandbyAzureContainerName(v string) {
	p.Set(standbyAzureContainerName, v)
}

// StandbyAzureAccessKey gets the Azure storage account access key for standby-clusters commands.
func StandbyAzureAccessKey() string { return Default().StandbyAzureAccessKey() }
func (p *Profile) StandbyAzureAccessKey() string {
	return p.GetString(standbyAzureAccessKey)
}

// SetStandbyAzureAccessKey sets the Azure storage account access key for standby-clusters commands.
func SetStandbyAzureAccessKey(v string) { Default().SetStandbyAzureAccessKey(v) }
func (p *Profile) SetStandbyAzureAccessKey(v string) {
	p.Set(standbyAzureAccessKey, v)
}

// StandbyAzureEndpoint gets the custom Azure Blob endpoint for emulators or non-public-cloud endpoints.
func StandbyAzureEndpoint() string { return Default().StandbyAzureEndpoint() }
func (p *Profile) StandbyAzureEndpoint() string {
	return p.GetString(standbyAzureEndpoint)
}

// SetStandbyAzureEndpoint sets the custom Azure Blob endpoint for emulators or non-public-cloud endpoints.
func SetStandbyAzureEndpoint(v string) { Default().SetStandbyAzureEndpoint(v) }
func (p *Profile) SetStandbyAzureEndpoint(v string) {
	p.Set(standbyAzureEndpoint, v)
}

// IsAccessSet return true if API keys have been set up.
// For Ops Manager we also check for the base URL.
func IsAccessSet() bool { return Default().IsAccessSet() }
func (p *Profile) IsAccessSet() bool {
	isSet := p.PublicAPIKey() != "" && p.PrivateAPIKey() != ""
	if p.Service() == OpsManagerService {
		isSet = isSet && p.OpsManagerURL() != ""
	}

	return isSet
}

// Map returns a map describing the configuration.
func Map() map[string]string { return Default().Map() }
func (p *Profile) Map() map[string]string {
	settings := viper.GetStringMapString(p.Name())
	profileSettings := make(map[string]string, len(settings)+1)
	for k, v := range settings {
		if k == privateAPIKey || k == AccessTokenField || k == RefreshTokenField ||
			k == standbyAWSSecretAccessKey || k == standbyAzureAccessKey {
			profileSettings[k] = "redacted"
		} else {
			profileSettings[k] = v
		}
	}

	return profileSettings
}

// SortedKeys returns the properties of the Profile sorted.
func SortedKeys() []string { return Default().SortedKeys() }
func (p *Profile) SortedKeys() []string {
	config := p.Map()
	keys := make([]string, 0, len(config))
	for k := range config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Delete deletes an existing configuration. The profiles are reloaded afterwards, as
// this edits the file directly.
func Delete() error { return Default().Delete() }
func (p *Profile) Delete() error {
	// Configuration needs to be deleted from toml, as viper doesn't support this yet.
	// FIXME :: change when https://github.com/spf13/viper/pull/519 is merged.
	settings := viper.AllSettings()

	t, err := toml.TreeFromMap(settings)
	if err != nil {
		return err
	}

	// Delete from the toml manually
	err = t.Delete(p.Name())
	if err != nil {
		return err
	}

	s := t.String()

	f, err := p.fs.OpenFile(p.Filename(), fileFlags, configPerm)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = f.WriteString(s)
	return err
}

func (p *Profile) Filename() string {
	return filepath.Join(p.configDir, "config.toml")
}

func Filename() string {
	return Default().Filename()
}

// Rename replaces the Profile to a new Profile name, overwriting any Profile that existed before.
func Rename(newProfileName string) error { return Default().Rename(newProfileName) }
func (p *Profile) Rename(newProfileName string) error {
	if err := validateName(newProfileName); err != nil {
		return err
	}

	// Configuration needs to be deleted from toml, as viper doesn't support this yet.
	// FIXME :: change when https://github.com/spf13/viper/pull/519 is merged.
	configurationAfterDelete := viper.AllSettings()

	t, err := toml.TreeFromMap(configurationAfterDelete)
	if err != nil {
		return err
	}

	t.Set(newProfileName, t.Get(p.Name()))

	err = t.Delete(p.Name())
	if err != nil {
		return err
	}

	s := t.String()

	f, err := p.fs.OpenFile(p.Filename(), fileFlags, configPerm)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.WriteString(s); err != nil {
		return err
	}

	return nil
}

func LoadMongoCLIConfig() error { return Default().LoadMongoCLIConfig(true) }
func (p *Profile) LoadMongoCLIConfig(readEnvironmentVars bool) error {
	if p.err != nil {
		return p.err
	}
	viper.SetConfigName("config")
	return p.load(readEnvironmentVars, MongoCLIEnvPrefix)
}

func (p *Profile) load(readEnvironmentVars bool, envPrefix string) error {
	viper.SetConfigType(configType)
	viper.SetConfigPermissions(configPerm)
	viper.AddConfigPath(p.configDir)
	viper.SetFs(p.fs)

	if readEnvironmentVars {
		viper.SetEnvPrefix(envPrefix)
		viper.AutomaticEnv()
	}

	// aliases only work for a config file, this won't work for env variables
	viper.RegisterAlias(baseURL, OpsManagerURLField)

	// If a config file is found, read it in.
	if err := viper.ReadInConfig(); err != nil {
		// ignore if it doesn't exists
		var e viper.ConfigFileNotFoundError
		if errors.As(err, &e) {
			return nil
		}
		return err
	}
	return nil
}

// Save the configuration to disk.
func Save() error { return Default().Save() }
func (p *Profile) Save() error {
	exists, err := afero.DirExists(p.fs, p.configDir)
	if err != nil {
		return err
	}
	if !exists {
		if err := p.fs.MkdirAll(p.configDir, defaultPermissions); err != nil {
			return err
		}
	}

	return viper.WriteConfigAs(p.Filename())
}

// OldMongoCLIConfigHome retrieves configHome path based used by MongoCLI.
//
// Deprecated: MongoCLI versions below v1.24.0 use this path.
func OldMongoCLIConfigHome() (string, error) {
	if home := os.Getenv("XDG_CONFIG_HOME"); home != "" {
		return home, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return path.Join(home, ".config"), nil
}

// CLIConfigHome retrieves configHome path.
func CLIConfigHome() (string, error) {
	home, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}

	return path.Join(home, "mongocli"), nil
}

func Path(f string) (string, error) {
	var p bytes.Buffer

	h, err := CLIConfigHome()
	if err != nil {
		return "", err
	}

	p.WriteString(h)
	p.WriteString(f)
	return p.String(), nil
}
