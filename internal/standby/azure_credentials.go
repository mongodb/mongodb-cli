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
	"errors"
	"fmt"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

// AzureCredentials holds the fields needed to create an Azure Blob client
// using the storage-account-key auth mode.
type AzureCredentials struct {
	AccountName   string
	AccountKey    string
	ContainerName string
	// Endpoint is an optional custom Blob service URL, used for emulators
	// (Azurite) or non-public-cloud endpoints. Empty means the default
	// https://<account>.blob.core.windows.net.
	Endpoint string
}

// Validate validates the Azure credentials. The account key's format is
// checked later by azblob.NewSharedKeyCredential, which decodes it.
func (c AzureCredentials) Validate() error {
	if c.AccountName == "" {
		return errors.New("a storage account name must be provided")
	}
	if c.ContainerName == "" {
		return errors.New("a container name must be provided")
	}
	if c.AccountKey == "" {
		return errors.New("a storage account access key must be provided")
	}
	return nil
}

// serviceURL returns the Blob service URL: the custom endpoint when set,
// otherwise the public-cloud default derived from the account name.
func (c AzureCredentials) serviceURL() string {
	if c.Endpoint != "" {
		return c.Endpoint
	}
	return fmt.Sprintf("https://%s.blob.core.windows.net", c.AccountName)
}

// newRawAzureClient builds an azblob.Client authenticated with the storage
// account key, mirroring newRawS3Client. Unlike the AWS credential chain, the
// shared-key construction needs no ambient context.
func newRawAzureClient(creds AzureCredentials) (*azblob.Client, error) {
	if err := creds.Validate(); err != nil {
		return nil, err
	}
	cred, err := azblob.NewSharedKeyCredential(creds.AccountName, creds.AccountKey)
	if err != nil {
		return nil, fmt.Errorf("invalid storage account key for account %s: %w", creds.AccountName, err)
	}
	client, err := azblob.NewClientWithSharedKeyCredential(creds.serviceURL(), cred, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating Azure Blob client for %s: %w", creds.serviceURL(), err)
	}
	return client, nil
}
