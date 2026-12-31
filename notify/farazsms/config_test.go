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

package farazsms

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestFarazSMSConfigUnmarshalYAML(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "valid config with defaults",
			yaml: `
api_key: test-key
line_number: "+983000505"
recipients:
  - "+989121234567"
`,
		},
		{
			name: "missing api_key and api_key_file",
			yaml: `
line_number: "+983000505"
recipients:
  - "+989121234567"
`,
			wantErr: "one of api_key or api_key_file must be configured",
		},
		{
			name: "both api_key and api_key_file",
			yaml: `
api_key: test-key
api_key_file: /tmp/key
line_number: "+983000505"
recipients:
  - "+989121234567"
`,
			wantErr: "at most one of api_key & api_key_file must be configured",
		},
		{
			name: "missing line_number",
			yaml: `
api_key: test-key
recipients:
  - "+989121234567"
`,
			wantErr: "missing line_number",
		},
		{
			name: "missing recipients",
			yaml: `
api_key: test-key
line_number: "+983000505"
`,
			wantErr: "missing recipients",
		},
		{
			name: "invalid number_format",
			yaml: `
api_key: test-key
line_number: "+983000505"
recipients:
  - "+989121234567"
number_format: arabic
`,
			wantErr: "invalid number_format",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfg FarazSMSConfig
			err := yaml.UnmarshalStrict([]byte(tc.yaml), &cfg)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "https://api.farazsms.com", cfg.APIURL.String())
			require.Equal(t, "english", cfg.NumberFormat)
			require.True(t, cfg.VSendResolved)
		})
	}
}
