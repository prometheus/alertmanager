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

package format

import (
	"bytes"
	"testing"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/api/v2/models"
)

func TestExtendedFormatConfig(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	uptime := strfmt.DateTime(time.Unix(0, 0).UTC())

	var buf bytes.Buffer
	formatter := &ExtendedFormatter{}
	formatter.SetOutput(&buf)

	require.NoError(t, formatter.FormatConfig(&models.AlertmanagerStatus{
		Config: &models.AlertmanagerConfig{Original: strPtr("route:\n  receiver: test\n")},
		Uptime: &uptime,
		VersionInfo: &models.VersionInfo{
			BuildUser: strPtr("root@host"),
			GoVersion: strPtr("go1.27.4"),
			Revision:  strPtr("abcdef"),
			Version:   strPtr("0.35.1"),
			Branch:    strPtr("HEAD"),
			BuildDate: strPtr("20261231-00:00:00"),
		},
	}))

	require.Equal(t, `route:
  receiver: test

buildUser root@host
goVersion go1.27.4
revision abcdef
version 0.35.1
branch HEAD
buildDate 20261231-00:00:00
uptime 1970-01-01T00:00:00.000Z
`, buf.String())
}
