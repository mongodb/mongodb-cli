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

package config

import (
	"fmt"
	"os"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
)

func TestCLIConfigHome(t *testing.T) {
	t.Run("with env set", func(t *testing.T) {
		expHome, err := os.UserConfigDir()
		expected := fmt.Sprintf("%s/mongocli", expHome)
		if err != nil {
			t.Fatalf("os.UserConfigDir() unexpected error: %v", err)
		}

		home, err := CLIConfigHome()
		if err != nil {
			t.Fatalf("MongoCLIConfigHome() unexpected error: %v", err)
		}
		if home != expected {
			t.Errorf("MongoCLIConfigHome() = %s; want '%s'", home, expected)
		}
	})
}

func TestOldMongoCLIConfigHome(t *testing.T) {
	t.Run("old home with XDG_CONFIG_HOME", func(t *testing.T) {
		const xdgHome = "my_config"
		t.Setenv("XDG_CONFIG_HOME", xdgHome)
		home, err := OldMongoCLIConfigHome()
		if err != nil {
			t.Fatalf("OldMongoCLIConfigHome() unexpected error: %v", err)
		}
		if home != xdgHome {
			t.Errorf("MongoCLIConfigHome() = %s; want '%s'", home, xdgHome)
		}
	})
	t.Run("old home without XDG_CONFIG_HOME", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		home, err := OldMongoCLIConfigHome()
		if err != nil {
			t.Fatalf("OldMongoCLIConfigHome() unexpected error: %v", err)
		}
		osHome, _ := os.UserHomeDir()
		if home != osHome+"/.config" {
			t.Errorf("OldMongoCLIConfigHome() = %s; want '%s/.config'", home, osHome)
		}
	})
}

func TestConfig_IsTrue(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{
			input: "true",
			want:  true,
		},
		{
			input: "True",
			want:  true,
		},
		{
			input: "t",
			want:  true,
		},
		{
			input: "T",
			want:  true,
		},
		{
			input: "TRUE",
			want:  true,
		},
		{
			input: "y",
			want:  true,
		},
		{
			input: "Y",
			want:  true,
		},
		{
			input: "yes",
			want:  true,
		},
		{
			input: "Yes",
			want:  true,
		},
		{
			input: "YES",
			want:  true,
		},
		{
			input: "1",
			want:  true,
		},
		{
			input: "false",
			want:  false,
		},
		{
			input: "f",
			want:  false,
		},
		{
			input: "unknown",
			want:  false,
		},
		{
			input: "0",
			want:  false,
		},
		{
			input: "",
			want:  false,
		},
	}
	for _, tt := range tests {
		if got := IsTrue(tt.input); got != tt.want {
			t.Errorf("IsTrue() get: %v, want %v", got, tt.want)
		}
	}
}

func TestConfig_SetName(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		require.NoError(t, SetName("default"))
		require.NoError(t, SetName("default-123"))
		require.NoError(t, SetName("default-test"))
	})

	t.Run("invalid", func(t *testing.T) {
		require.Error(t, SetName("d.efault"))
		require.Error(t, SetName("default.123"))
		require.Error(t, SetName("default.test"))
	})
}

func TestConfig_Rename(t *testing.T) {
	// Rename writes the global viper settings to p.Filename(). Called on the
	// real Default profile that path is the developer's actual config.toml,
	// and in a unit test viper holds nothing loaded — so the write empties the
	// real file. Run the test against an isolated in-memory profile instead,
	// like the integration tests in profile_integration_test.go do.
	isolatedProfile := func(t *testing.T) *Profile {
		t.Helper()
		return &Profile{
			name:      DefaultProfile,
			configDir: t.TempDir(),
			fs:        afero.NewMemMapFs(),
		}
	}

	t.Run("valid", func(t *testing.T) {
		for _, name := range []string{"default", "default-123", "default-test"} {
			require.NoError(t, isolatedProfile(t).Rename(name))
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for _, name := range []string{"d.efault", "default.123", "default.test"} {
			require.Error(t, isolatedProfile(t).Rename(name))
		}
	})
}

func TestStandbyStateFileKey_PropertyScoping(t *testing.T) {
	// The DR state file key is provider-scoped: AWS keeps the legacy-named
	// standby_clusters_s3_key (pre-Azure automation writes it — its read path
	// must never change), Azure gets its own azure_key. A provider-NEUTRAL
	// second property must not exist: a neutral slot would shadow the s3 key
	// updates legacy automation makes (config set standby_clusters_s3_key /
	// MCLI_STANDBY_CLUSTERS_S3_KEY) with a stale value.
	hasS3Key, hasAzureKey, hasNeutralKey := false, false, false
	for _, p := range Properties() {
		switch p {
		case "standby_clusters_s3_key":
			hasS3Key = true
		case "standby_clusters_azure_key":
			hasAzureKey = true
		case "standby_clusters_state_file_key", "standby_clusters_key":
			hasNeutralKey = true
		}
	}
	if !hasS3Key {
		t.Fatal("standby_clusters_s3_key must stay a registered property")
	}
	if !hasAzureKey {
		t.Fatal("standby_clusters_azure_key must be a registered property")
	}
	if hasNeutralKey {
		t.Fatal("no provider-neutral key property may exist: it would shadow legacy s3-key updates")
	}
}
