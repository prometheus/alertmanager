// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package apprise

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestAppriseConfigDefaults(t *testing.T) {
	t.Parallel()
	var cfg AppriseConfig
	require.NoError(t, yaml.UnmarshalStrict([]byte(`
url: https://apprise.example.com/
config_id: my-config
`), &cfg))

	require.True(t, cfg.SendResolved())
	require.Equal(t, "https://apprise.example.com/", cfg.URL.String())
	require.Empty(t, cfg.Tags)
	require.Equal(t, DefaultAppriseConfig.Title, cfg.Title)
	require.Equal(t, DefaultAppriseConfig.Message, cfg.Message)
	require.Equal(t, DefaultAppriseConfig.Type, cfg.Type)
	require.Equal(t, "text", cfg.Format)
}

func TestAppriseConfigValidation(t *testing.T) {
	t.Parallel()
	const badFormat = "unknown format on apprise_config, must be text, markdown or html"
	tests := []struct {
		name     string
		in       string
		expected string
	}{
		{
			name:     "missing url",
			in:       `config_id: my-config`,
			expected: "missing url on apprise_config",
		},
		{
			name:     "unsupported url scheme",
			in:       "url: discord://a/b\nconfig_id: my-config",
			expected: `unsupported scheme "discord" for URL`,
		},
		{
			name:     "missing config id",
			in:       `url: https://apprise.example.com`,
			expected: "one of config_id or config_id_file must be configured",
		},
		{
			name:     "both config id and file",
			in:       "url: https://apprise.example.com\nconfig_id: my-config\nconfig_id_file: /config_id",
			expected: "at most one of config_id & config_id_file must be configured",
		},
		{
			name:     "blank config id",
			in:       "url: https://apprise.example.com\nconfig_id: ' '",
			expected: "config_id is empty or invalid",
		},
		{
			name:     "single dot config id",
			in:       "url: https://apprise.example.com\nconfig_id: '.'",
			expected: "config_id is empty or invalid",
		},
		{
			name:     "double dot config id",
			in:       "url: https://apprise.example.com\nconfig_id: '..'",
			expected: "config_id is empty or invalid",
		},
		{
			name:     "unknown format",
			in:       "url: https://apprise.example.com\nconfig_id: my-config\nformat: rtf",
			expected: badFormat,
		},
		{
			name:     "empty format",
			in:       "url: https://apprise.example.com\nconfig_id: my-config\nformat: ''",
			expected: badFormat,
		},
		{
			name:     "unknown field",
			in:       "url: https://apprise.example.com\nconfig_id: my-config\nurls: json://localhost",
			expected: "field urls not found",
		},
		{
			name: "config id from file",
			in:   "url: https://apprise.example.com\nconfig_id_file: /config_id",
		},
		{
			name: "markdown format",
			in:   "url: https://apprise.example.com\nconfig_id: my-config\nformat: markdown",
		},
		{
			name: "html format",
			in:   "url: https://apprise.example.com\nconfig_id: my-config\nformat: html",
		},
		{
			name: "config id hidden by the API",
			in:   "url: https://apprise.example.com\nconfig_id: <secret>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var cfg AppriseConfig
			err := yaml.UnmarshalStrict([]byte(tt.in), &cfg)
			if tt.expected == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.expected)
		})
	}
}

func TestAppriseConfigHidesSecrets(t *testing.T) {
	t.Parallel()
	var cfg AppriseConfig
	require.NoError(t, yaml.UnmarshalStrict([]byte(`
url: https://user:url-password@apprise.example.com/
config_id: my-config
http_config:
  basic_auth:
    username: user
    password: my-password
`), &cfg))

	asYAML, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	asJSON, err := json.Marshal(cfg)
	require.NoError(t, err)

	for _, out := range []string{string(asYAML), string(asJSON)} {
		require.NotContains(t, out, "url-password")
		require.NotContains(t, out, "my-config")
		require.NotContains(t, out, "my-password")
	}
}
