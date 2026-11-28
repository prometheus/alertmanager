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

package cli

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/config"
)

func Test_TestReceivers_Error(t *testing.T) {
	ctx := context.Background()
	parseContext := kingpin.ParseContext{}

	t.Run("invalid alertmanager config", func(t *testing.T) {
		test := testReceiversCmd{
			configFile: "testdata/conf.bad.yml",
		}

		err := test.testReceivers(ctx, &parseContext)
		require.Error(t, err)
		require.Equal(t, ErrInvalidConfigFile.Error(), err.Error())
	})

	t.Run("invalid alert", func(t *testing.T) {
		test := testReceiversCmd{
			configFile: "testdata/conf.receiver.yml",
			alertFile:  "testdata/conf.bad-alert.yml",
		}

		err := test.testReceivers(ctx, &parseContext)
		require.Error(t, err)
		require.Equal(t, ErrInvalidAlertFile.Error(), err.Error())
	})

	t.Run("no receivers", func(t *testing.T) {
		test := testReceiversCmd{
			configFile: "testdata/conf.good.yml",
		}

		err := test.testReceivers(ctx, &parseContext)
		require.Error(t, err)
		require.Equal(t, ErrNoReceivers.Error(), err.Error())
	})
}

func TestSelectReceivers(t *testing.T) {
	t.Parallel()

	receivers := []config.Receiver{{Name: "a"}, {Name: "b"}, {Name: "c"}}

	t.Run("all receivers by default", func(t *testing.T) {
		t.Parallel()
		got, err := selectReceivers(receivers, nil)
		require.NoError(t, err)
		require.Equal(t, receivers, got)
	})

	t.Run("selected receivers in config order", func(t *testing.T) {
		t.Parallel()
		got, err := selectReceivers(receivers, []string{"c", "a", "a"})
		require.NoError(t, err)
		require.Equal(t, []config.Receiver{{Name: "a"}, {Name: "c"}}, got)
	})

	t.Run("unknown receivers", func(t *testing.T) {
		t.Parallel()
		_, err := selectReceivers(receivers, []string{"a", "z", "y"})
		require.ErrorIs(t, err, ErrUnknownReceiver)
		require.ErrorContains(t, err, "y, z")
	})
}

func Test_TestReceivers_Command(t *testing.T) {
	t.Parallel()

	ok := newRecordingServer(t, http.StatusOK)
	failing := newRecordingServer(t, http.StatusInternalServerError)

	configFile := filepath.Join(t.TempDir(), "alertmanager.yml")
	require.NoError(t, os.WriteFile(configFile, fmt.Appendf(nil, `
route:
  receiver: ok
receivers:
  - name: ok
    webhook_configs:
      - url: %s/ok
  - name: failing
    webhook_configs:
      - url: %s/failing
`, ok.URL, failing.URL), 0o600))

	ctx := context.Background()
	parseContext := kingpin.ParseContext{}

	t.Run("selected receiver succeeds", func(t *testing.T) {
		test := testReceiversCmd{configFile: configFile, receivers: []string{"ok"}}
		require.NoError(t, test.testReceivers(ctx, &parseContext))
	})

	t.Run("failing receiver fails the command", func(t *testing.T) {
		test := testReceiversCmd{configFile: configFile}
		require.ErrorIs(t, test.testReceivers(ctx, &parseContext), ErrTestFailed)
	})

	t.Run("unknown receiver", func(t *testing.T) {
		test := testReceiversCmd{configFile: configFile, receivers: []string{"missing"}}
		require.ErrorIs(t, test.testReceivers(ctx, &parseContext), ErrUnknownReceiver)
	})

	okPaths, _ := ok.requests()
	failingPaths, _ := failing.requests()
	require.Equal(t, []string{"/ok", "/ok"}, okPaths)
	require.NotEmpty(t, failingPaths)
}
