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
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/api/v2/models"
)

func TestGroupFormatter(t *testing.T) {
	t.Parallel()

	formatter, ok := Formatters["group"]
	require.True(t, ok, "group output formatter must be registered")
	t.Cleanup(func() { formatter.SetOutput(os.Stdout) })

	for _, tc := range []struct {
		name   string
		alerts []*models.GettableAlert
		want   string
	}{
		{
			name: "empty",
			want: "Alertname  Count\n",
		},
		{
			name: "same name with different instances",
			alerts: []*models.GettableAlert{
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Test_Alert", "instance": "one"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Test_Alert", "instance": "two"}}},
			},
			want: "Alertname   Count\nTest_Alert  2\n",
		},
		{
			name: "sorted names",
			alerts: []*models.GettableAlert{
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Test_Alert", "instance": "one"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Check_Foo_Fails", "instance": "one"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Check_Foo_Fails", "instance": "two"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Test_Alert", "instance": "two"}}},
			},
			want: "Alertname        Count\nCheck_Foo_Fails  2\nTest_Alert       2\n",
		},
		{
			name: "missing and empty alert names",
			alerts: []*models.GettableAlert{
				{Alert: models.Alert{Labels: models.LabelSet{"instance": "one"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "", "instance": "two"}}},
				{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Named"}}},
			},
			want: "Alertname  Count\n           2\nNamed      1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append([]*models.GettableAlert(nil), tc.alerts...)
			var out bytes.Buffer
			formatter.SetOutput(&out)
			require.NoError(t, formatter.FormatAlerts(tc.alerts))
			require.Equal(t, tc.want, out.String())
			require.Equal(t, original, tc.alerts, "formatting must not reorder the input alerts")
		})
	}

	t.Run("write error", func(t *testing.T) {
		formatter.SetOutput(groupErrorWriter{})
		require.ErrorIs(t, formatter.FormatAlerts(nil), io.ErrClosedPipe)
	})

	t.Run("row write error", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			alertname string
		}{
			{name: "newline", alertname: "A\nB"},
			{name: "form feed", alertname: "A\fB"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var out groupFailOnceWriter
				formatter.SetOutput(&out)
				alerts := []*models.GettableAlert{
					{Alert: models.Alert{Labels: models.LabelSet{"alertname": tc.alertname}}},
					{Alert: models.Alert{Labels: models.LabelSet{"alertname": "Z"}}},
				}
				require.ErrorIs(t, formatter.FormatAlerts(alerts), io.ErrClosedPipe)
				require.Equal(t, 1, out.writes, "formatting must stop after a row write fails")
			})
		}
	})

	t.Run("other output uses simple format", func(t *testing.T) {
		var out bytes.Buffer
		formatter.SetOutput(&out)
		require.NoError(t, formatter.FormatSilences(nil))
		require.Equal(t, "ID  Matchers  Ends At  Created By  Comment  \n", out.String())
	})
}

type groupErrorWriter struct{}

func (groupErrorWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

type groupFailOnceWriter struct {
	bytes.Buffer
	writes int
}

func (writer *groupFailOnceWriter) Write(p []byte) (int, error) {
	writer.writes++
	if writer.writes == 1 {
		return 0, io.ErrClosedPipe
	}
	return writer.Buffer.Write(p)
}
