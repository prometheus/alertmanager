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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/notify/test"
)

func TestFarazSMSNotifySuccess(t *testing.T) {
	var gotPath, gotAPIKey string
	var gotBody simpleSMSRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("Api-Key")
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"meta":{"status":true,"message":"OK"},"data":{"message_outbox_ids":[101]}}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	cfg := &FarazSMSConfig{
		HTTPConfig:   &commoncfg.HTTPClientConfig{},
		APIURL:       &amcommoncfg.URL{URL: u},
		APIKey:       commoncfg.Secret("secret-faraz-key"),
		LineNumber:   "+983000505",
		Recipients:   []string{"+989121234567", "+989129876543"},
		Message:      `{{ template "farazsms.default.message" . }}`,
		NumberFormat: "english",
	}

	notifier, err := New(cfg, test.CreateTmpl(t), promslog.NewNopLogger())
	require.NoError(t, err)

	ctx := notify.WithGroupKey(context.Background(), "test-group")
	a := &alert.Alert{
		Alert: model.Alert{
			Labels: model.LabelSet{"alertname": "HighCPU", "severity": "critical"},
		},
	}

	verdict := notifier.Notify(ctx, a)
	require.NoError(t, verdict.Err())
	require.Equal(t, "/ws/v1/sms/simple", gotPath)
	require.Equal(t, "secret-faraz-key", gotAPIKey)
	require.Equal(t, "+983000505", gotBody.LineNumber)
	require.Equal(t, []string{"+989121234567", "+989129876543"}, gotBody.Recipients)
	require.Equal(t, "english", gotBody.NumberFormat)
	require.Contains(t, gotBody.Text, "HighCPU")
}

func TestFarazSMSNotifyAPIKeyFileAndErrors(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "faraz.key")
	require.NoError(t, os.WriteFile(keyFile, []byte("file-api-key\n"), 0o600))

	tests := []struct {
		name        string
		statusCode  int
		respBody    string
		wantErr     bool
		wantRetry   bool
	}{
		{
			name:       "http 500 is retryable",
			statusCode: http.StatusInternalServerError,
			respBody:   `{"meta":{"status":false,"message":"internal error"}}`,
			wantErr:    true,
			wantRetry:  true,
		},
		{
			name:       "http 401 is unrecoverable",
			statusCode: http.StatusUnauthorized,
			respBody:   `{"meta":{"status":false,"message":"unauthorized"}}`,
			wantErr:    true,
			wantRetry:  false,
		},
		{
			name:       "http 200 with meta.status false is unrecoverable",
			statusCode: http.StatusOK,
			respBody:   `{"meta":{"status":false,"message":"insufficient credit"}}`,
			wantErr:    true,
			wantRetry:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "file-api-key", r.Header.Get("Api-Key"))
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			cfg := &FarazSMSConfig{
				HTTPConfig:   &commoncfg.HTTPClientConfig{},
				APIURL:       &amcommoncfg.URL{URL: u},
				APIKeyFile:   keyFile,
				LineNumber:   "+983000505",
				Recipients:   []string{"+989121234567"},
				Message:      "Alert firing",
				NumberFormat: "english",
			}

			notifier, err := New(cfg, test.CreateTmpl(t), promslog.NewNopLogger())
			require.NoError(t, err)

			ctx := notify.WithGroupKey(context.Background(), "test-group")
			verdict := notifier.Notify(ctx, &alert.Alert{})
			if tc.wantErr {
				require.Error(t, verdict.Err())
				require.Equal(t, tc.wantRetry, verdict.ShouldRetry())
			} else {
				require.NoError(t, verdict.Err())
			}
		})
	}
}
