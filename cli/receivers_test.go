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
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/config"
)

// recordingServer is an HTTP server that records the path of every request
// it receives and answers with the given status code.
type recordingServer struct {
	*httptest.Server

	mtx    sync.Mutex
	paths  []string
	bodies []string
}

func newRecordingServer(t *testing.T, status int) *recordingServer {
	t.Helper()
	s := &recordingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mtx.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.bodies = append(s.bodies, string(b))
		s.mtx.Unlock()
		w.WriteHeader(status)
		// Rocket.Chat expects a JSON body in the response.
		_, _ = io.WriteString(w, `{"success": true}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *recordingServer) requests() ([]string, []string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return append([]string(nil), s.paths...), append([]string(nil), s.bodies...)
}

func loadTestReceiversConfig(t *testing.T, cfg string) *config.Config {
	t.Helper()
	c, err := config.Load(cfg)
	require.NoError(t, err)
	return c
}

func TestTestReceivers_Integrations(t *testing.T) {
	t.Parallel()

	teams := newRecordingServer(t, http.StatusAccepted)
	rocket := newRecordingServer(t, http.StatusOK)
	hook := newRecordingServer(t, http.StatusOK)

	cfg := loadTestReceiversConfig(t, fmt.Sprintf(`
route:
  receiver: teams
receivers:
  - name: teams
    msteamsv2_configs:
      - webhook_url: %[1]s/teams
  - name: rocketchat
    rocketchat_configs:
      - api_url: %[2]s
        token_id: id
        token: secret
        channel: "#alerts"
  - name: webhook
    webhook_configs:
      - url: %[3]s/hook
  - name: empty
`, teams.URL, rocket.URL, hook.URL))

	tmpl, err := getTemplate(cfg)
	require.NoError(t, err)

	result, err := TestReceivers(context.Background(), TestReceiversParams{Receivers: cfg.Receivers}, tmpl)
	require.NoError(t, err)

	got := map[string][]TestReceiverConfigResult{}
	for _, r := range result.Receivers {
		got[r.Name] = r.ConfigResults
	}
	require.Len(t, got, 4)
	require.Empty(t, got["empty"])
	for name, integration := range map[string]string{
		"teams":      "msteamsv2",
		"rocketchat": "rocketchat",
		"webhook":    "webhook",
	} {
		require.Len(t, got[name], 1, name)
		require.Equal(t, integration, got[name][0].Name, name)
		require.Equal(t, "ok", got[name][0].Status, name)
		require.NoError(t, got[name][0].Error, name)
	}

	paths, bodies := teams.requests()
	require.Equal(t, []string{"/teams"}, paths)
	require.Contains(t, bodies[0], "TestAlert")

	paths, bodies = rocket.requests()
	require.Equal(t, []string{"/api/v1/chat.postMessage"}, paths)
	require.Contains(t, bodies[0], "TestAlert")

	paths, bodies = hook.requests()
	require.Equal(t, []string{"/hook"}, paths)
	require.Contains(t, bodies[0], "TestAlert")
}

func TestTestReceivers_FailedNotification(t *testing.T) {
	t.Parallel()

	rocket := newRecordingServer(t, http.StatusInternalServerError)

	cfg := loadTestReceiversConfig(t, fmt.Sprintf(`
route:
  receiver: rocketchat
receivers:
  - name: rocketchat
    rocketchat_configs:
      - api_url: %s
        token_id: id
        token: secret
        channel: "#alerts"
`, rocket.URL))

	tmpl, err := getTemplate(cfg)
	require.NoError(t, err)

	result, err := TestReceivers(context.Background(), TestReceiversParams{Receivers: cfg.Receivers}, tmpl)
	require.NoError(t, err)
	require.Len(t, result.Receivers, 1)
	require.Len(t, result.Receivers[0].ConfigResults, 1)
	require.Equal(t, "rocketchat", result.Receivers[0].ConfigResults[0].Name)
	require.Equal(t, "failed", result.Receivers[0].ConfigResults[0].Status)
	require.Error(t, result.Receivers[0].ConfigResults[0].Error)
}

func TestTestReceivers_CustomAlert(t *testing.T) {
	t.Parallel()

	hook := newRecordingServer(t, http.StatusOK)

	cfg := loadTestReceiversConfig(t, fmt.Sprintf(`
route:
  receiver: webhook
receivers:
  - name: webhook
    webhook_configs:
      - url: %s/hook
`, hook.URL))

	tmpl, err := getTemplate(cfg)
	require.NoError(t, err)

	params := TestReceiversParams{
		Receivers: cfg.Receivers,
		Alert: &TestReceiversAlertParams{
			Labels:      model.LabelSet{"severity": "critical"},
			Annotations: model.LabelSet{"summary": "custom summary"},
		},
	}
	result, err := TestReceivers(context.Background(), params, tmpl)
	require.NoError(t, err)
	require.Equal(t, "critical", string(result.Alert.Labels["severity"]))
	require.Equal(t, "TestAlert", string(result.Alert.Labels["alertname"]))
	require.Equal(t, "custom summary", string(result.Alert.Annotations["summary"]))

	_, bodies := hook.requests()
	require.Len(t, bodies, 1)
	require.Contains(t, bodies[0], `"severity":"critical"`)
	require.Contains(t, bodies[0], `"summary":"custom summary"`)
}

func TestTestReceivers_StableIntegrationOrder(t *testing.T) {
	t.Parallel()

	hook := newRecordingServer(t, http.StatusOK)
	teams := newRecordingServer(t, http.StatusAccepted)

	cfg := loadTestReceiversConfig(t, fmt.Sprintf(`
route:
  receiver: all
receivers:
  - name: all
    webhook_configs:
      - url: %[1]s/first
      - url: %[1]s/second
    msteamsv2_configs:
      - webhook_url: %[2]s/teams
`, hook.URL, teams.URL))

	tmpl, err := getTemplate(cfg)
	require.NoError(t, err)

	for range 5 {
		result, err := TestReceivers(context.Background(), TestReceiversParams{Receivers: cfg.Receivers}, tmpl)
		require.NoError(t, err)
		require.Len(t, result.Receivers, 1)

		var names []string
		for _, r := range result.Receivers[0].ConfigResults {
			names = append(names, r.Name)
		}
		require.Equal(t, []string{"msteamsv2", "webhook", "webhook"}, names)
	}
}
