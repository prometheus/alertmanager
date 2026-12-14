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

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/app"
	"github.com/prometheus/alertmanager/statestore"
)

// memStateStore is a statestore.Store that keeps the snapshots in memory.
type memStateStore struct {
	mtx  sync.Mutex
	data map[string][]byte
}

func (s *memStateStore) Load(_ context.Context, name string) ([]byte, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.data[name], nil
}

func (s *memStateStore) Save(_ context.Context, name string, data []byte) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.data[name] = data
	return nil
}

func (s *memStateStore) get(name string) []byte {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.data[name]
}

// stateTestInstance is an instance that sends notifications to a webhook,
// with its own metrics registry.
type stateTestInstance struct {
	*instance
	reg *prometheus.Registry
}

func startStateTestInstance(t *testing.T, webhookURL string, store statestore.Store) stateTestInstance {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "alertmanager.yml")
	require.NoError(t, os.WriteFile(configPath, fmt.Appendf(nil, `route:
  receiver: webhook
  group_by: [alertname]
  group_wait: 10ms
  group_interval: 1h
  repeat_interval: 1h
receivers:
  - name: webhook
    webhook_configs:
      - url: %q
`, webhookURL), 0o600))

	reg := prometheus.NewRegistry()
	inst := startInstance(t, instanceOptions{}, func(o *app.Options) {
		o.ConfigFile = configPath
		o.Registerer = reg
		o.StateStore = store
		// Save the state often, so that the test can see in the store when
		// a notification has been logged.
		o.MaintenanceInterval = 10 * time.Millisecond
	})
	return stateTestInstance{instance: inst, reg: reg}
}

func (i stateTestInstance) postAlert(t *testing.T, name string) {
	t.Helper()
	body := fmt.Sprintf(`[{"labels":{"alertname":%q}}]`, name)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, i.webURL("/api/v2/alerts"), bytes.NewReader([]byte(body)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := i.httpClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
}

// waitNflogQueried waits until the notification pipeline has checked the
// notification log, which it does before each notification it could send.
func (i stateTestInstance) waitNflogQueried(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		mfs, err := i.reg.Gather()
		if err != nil {
			return false
		}
		for _, mf := range mfs {
			if mf.GetName() == "alertmanager_nflog_queries_total" && len(mf.GetMetric()) == 1 {
				return mf.GetMetric()[0].GetCounter().GetValue() > 0
			}
		}
		return false
	}, requestTimeout, 10*time.Millisecond)
}

// waitNflogSaved waits until a snapshot of a non-empty notification log has
// been saved to the store, that is, until a sent notification has been logged.
func waitNflogSaved(t *testing.T, store *memStateStore) {
	t.Helper()
	require.Eventually(t, func() bool { return len(store.get(statestore.NotificationLog)) > 0 }, requestTimeout, 10*time.Millisecond)
}

func (i stateTestInstance) silences(t *testing.T) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, i.webURL("/api/v2/silences"), nil)
	require.NoError(t, err)
	response, err := i.httpClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	b, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return string(b)
}

// stop stops the instance. Like the cleanup of startInstance, it first closes
// the idle client connections: the HTTP server waits up to 5 seconds for a
// connection that has not sent a request yet, which is longer than ctx.
func (i stateTestInstance) stop(t *testing.T) {
	t.Helper()
	i.httpClient.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	require.NoError(t, i.app.Stop(ctx))
}

// TestStateStoreRestartOnEmptyDataDir restarts Alertmanager on an empty
// DataDir, as after a restart without persistent storage. With the same
// StateStore the restarted instance keeps the silences and does not send the
// notification for a firing alert again. Without it, it does both.
func TestStateStoreRestartOnEmptyDataDir(t *testing.T) {
	// The webhook answers some time after it has received the notification.
	// Until then the notification is not in the notification log: stopping
	// the instance cancels it, and it is never logged. So the test waits for
	// the notification log, not for the webhook.
	var notifications atomic.Int64
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		notifications.Add(1)
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(webhook.Close)

	store := &memStateStore{data: map[string][]byte{}}

	// The first instance notifies about the alert once.
	first := startStateTestInstance(t, webhook.URL, store)
	first.postAlert(t, "Restart")
	waitNflogSaved(t, store)
	require.Equal(t, int64(1), notifications.Load())
	silenceID := createV2Silence(t, first.instance, "Other", time.Now().Add(time.Hour))
	first.stop(t)
	require.NotEmpty(t, store.get(statestore.NotificationLog))
	require.NotEmpty(t, store.get(statestore.Silences))

	// A new instance with the same store, on an empty DataDir, keeps the
	// silence and does not notify about the same alert again.
	second := startStateTestInstance(t, webhook.URL, store)
	require.Contains(t, second.silences(t), silenceID)
	second.postAlert(t, "Restart")
	second.waitNflogQueried(t)
	require.Never(t, func() bool { return notifications.Load() != 1 }, 500*time.Millisecond, 10*time.Millisecond)
	second.stop(t)

	// Control: without the store, a new instance has lost the silence and
	// notifies about the alert again.
	third := startStateTestInstance(t, webhook.URL, nil)
	require.NotContains(t, third.silences(t), silenceID)
	third.postAlert(t, "Restart")
	third.waitNflogQueried(t)
	require.Eventually(t, func() bool { return notifications.Load() == 2 }, requestTimeout, 10*time.Millisecond)
	third.stop(t)
}
