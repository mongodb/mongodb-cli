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

//go:build unit

package automation

import (
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/mongodb/mongodb-cli/mongocli/v2/internal/mocks"
	"github.com/spf13/afero"
	"go.mongodb.org/ops-manager/opsmngr"
)

func TestAutomationUpdate_Run(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockAutomationUpdater(ctrl)

	expected := &opsmngr.AutomationConfig{
		Version: 1,
	}
	appFS := afero.NewMemMapFs()
	// create test file
	fileJSON := `
{
"version": 1
}`
	fileName := "om_automation_test.json"
	_ = afero.WriteFile(appFS, fileName, []byte(fileJSON), 0600)
	createOpts := &UpdateOpts{
		store:    mockStore,
		fs:       appFS,
		filename: fileName,
	}

	mockStore.
		EXPECT().
		UpdateAutomationConfig(createOpts.ProjectID, expected).
		Return(nil).
		Times(1)

	if err := createOpts.Run(); err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
}

// Regression test for CLOUDP-490696: the automation config's standby
// sections (crossClusterRelays, standbyModifications) must survive
// file load and be handed to the store unchanged. The expected value is
// hand-built rather than decoded from the fixture so a dependency
// regression that silently drops the fields fails this test instead of
// comparing stripped against stripped.
func TestAutomationUpdate_RunStandbySections(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockAutomationUpdater(ctrl)

	awsConfig := map[string]interface{}{
		"awsBucketName":     "bucket",
		"awsRegion":         "us-east-1",
		"s3PathStyleAccess": true,
	}
	expected := &opsmngr.AutomationConfig{
		Version: 7,
		CrossClusterRelays: []*map[string]interface{}{
			{
				"deploymentPhase": "LIVE",
				"initialMode":     "STANDBY",
				"replicaSetId":    "rs0",
				"outboundStorage": map[string]interface{}{
					"clusterPrefix": "mycluster-B",
					"omAccess":      nil,
					"awsConfig":     awsConfig,
				},
				"inboundStorage": map[string]interface{}{
					"clusterPrefix": "mycluster-A",
				},
			},
		},
		StandbyModifications: []*map[string]interface{}{
			{
				"replicaSetId": "rs0",
				"patches":      []interface{}{"Standby"},
				"operations": map[string]interface{}{
					"Standby": []interface{}{
						map[string]interface{}{
							"op":    "replace",
							"path":  "/replicaSets/0/members/0/priority",
							"value": float64(0),
						},
					},
				},
			},
		},
	}

	fileJSON := `
{
  "version": 7,
  "crossClusterRelays": [{
    "deploymentPhase": "LIVE",
    "initialMode": "STANDBY",
    "replicaSetId": "rs0",
    "outboundStorage": {
      "clusterPrefix": "mycluster-B",
      "omAccess": null,
      "awsConfig": {
        "awsBucketName": "bucket",
        "awsRegion": "us-east-1",
        "s3PathStyleAccess": true
      }
    },
    "inboundStorage": {"clusterPrefix": "mycluster-A"}
  }],
  "standbyModifications": [{
    "replicaSetId": "rs0",
    "patches": ["Standby"],
    "operations": {
      "Standby": [{"op": "replace", "path": "/replicaSets/0/members/0/priority", "value": 0}]
    }
  }]
}`
	appFS := afero.NewMemMapFs()
	fileName := "om_automation_standby_test.json"
	_ = afero.WriteFile(appFS, fileName, []byte(fileJSON), 0600)
	createOpts := &UpdateOpts{
		store:    mockStore,
		fs:       appFS,
		filename: fileName,
	}

	mockStore.
		EXPECT().
		UpdateAutomationConfig(createOpts.ProjectID, expected).
		Return(nil).
		Times(1)

	if err := createOpts.Run(); err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
}
