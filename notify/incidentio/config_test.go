// Copyright 2025 Prometheus Team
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

package incidentio

import (
	"testing"

	"go.yaml.in/yaml/v2"
)

func TestIncidentioNegativeTimeout(t *testing.T) {
	in := `
url: 'http://example.com'
alert_source_token: 'xyz'
timeout: -5s
`
	var cfg IncidentioConfig
	err := yaml.UnmarshalStrict([]byte(in), &cfg)
	expected := "timeout must not be negative in incident.io config"
	if err == nil {
		t.Fatalf("no error returned, expected: %s", expected)
	}
	if err.Error() != expected {
		t.Errorf("expected: %s, got: %v", expected, err)
	}
}
