// Copyright 2022 Prometheus Team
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

package webex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/notify/test"
)

func TestWebexRetry(t *testing.T) {
	testWebhookURL, err := url.Parse("https://api.ciscospark.com/v1/message")
	require.NoError(t, err)

	notifier, err := New(
		&WebexConfig{
			HTTPConfig: &commoncfg.HTTPClientConfig{},
			APIURL:     &amcommoncfg.URL{URL: testWebhookURL},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	retryCodes := append(test.DefaultRetryCodes(), http.StatusTooManyRequests)
	for statusCode, expected := range test.RetryTests(retryCodes) {
		actual, _ := notifier.retrier.Check(statusCode, nil)
		require.Equal(t, expected, actual, "error on status %d", statusCode)
	}
}

func TestWebexTemplating(t *testing.T) {
	tc := []struct {
		name string

		cfg       *WebexConfig
		Message   string
		expJSON   string
		commonCfg *commoncfg.HTTPClientConfig

		retry     bool
		errMsg    string
		expHeader string
	}{
		{
			name: "with a valid message and a set http_config.authorization, it is formatted as expected",
			cfg: &WebexConfig{
				Message: `{{ template "webex.default.message" . }}`,
			},
			commonCfg: &commoncfg.HTTPClientConfig{
				Authorization: &commoncfg.Authorization{Type: "Bearer", Credentials: "anewsecret"},
			},

			expJSON:   `{"markdown":"\n\nAlerts Firing:\nLabels:\n - lbl1 = val1\n - lbl3 = val3\nAnnotations:\nSource: \nLabels:\n - lbl1 = val1\n - lbl2 = val2\nAnnotations:\nSource: \n\n\n\n"}`,
			retry:     false,
			expHeader: "Bearer anewsecret",
		},
		{
			name: "with message templating errors, it fails.",
			cfg: &WebexConfig{
				Message: "{{ ",
			},
			commonCfg: &commoncfg.HTTPClientConfig{},
			errMsg:    "template: :1: unclosed action",
		},
		{
			name: "with roomID templating errors, it fails.",
			cfg: &WebexConfig{
				Message: "hello",
				RoomID:  `{{ template "no.such.template" . }}`,
			},
			commonCfg: &commoncfg.HTTPClientConfig{},
			errMsg:    "no.such.template",
		},
		{
			name: "with a valid roomID set, the roomID is used accordingly.",
			cfg: &WebexConfig{
				RoomID: "my-room-id",
			},
			commonCfg: &commoncfg.HTTPClientConfig{},
			expJSON:   `{"markdown":"", "roomId":"my-room-id"}`,
			retry:     false,
		},
		{
			name: "with a valid roomID template, the roomID is used accordingly.",
			cfg: &WebexConfig{
				RoomID: "{{.GroupLabels.webex_room_id}}",
			},
			commonCfg: &commoncfg.HTTPClientConfig{},
			expJSON:   `{"markdown":"", "roomId":"group-label-room-id"}`,
			retry:     false,
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			var out []byte
			var header http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var err error
				out, err = io.ReadAll(r.Body)
				header = r.Header.Clone()
				require.NoError(t, err)
			}))
			defer srv.Close()
			u, _ := url.Parse(srv.URL)

			tt.cfg.APIURL = &amcommoncfg.URL{URL: u}
			tt.cfg.HTTPConfig = tt.commonCfg
			notifierWebex, err := New(tt.cfg, test.CreateTmpl(t), promslog.NewNopLogger())
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = notify.WithGroupKey(ctx, "1")
			ctx = notify.WithGroupLabels(ctx, model.LabelSet{"webex_room_id": "group-label-room-id"})

			verdict := notifierWebex.Notify(ctx, []*alert.Alert{
				alert.New(model.Alert{
					Labels: model.LabelSet{
						"lbl1": "val1",
						"lbl3": "val3",
					},
					StartsAt: time.Now(),
					EndsAt:   time.Now().Add(time.Hour),
				}, time.Time{}, false),
				alert.New(model.Alert{
					Labels: model.LabelSet{
						"lbl1": "val1",
						"lbl2": "val2",
					},
					StartsAt: time.Now(),
					EndsAt:   time.Now().Add(time.Hour),
				}, time.Time{}, false),
			}...)
			if tt.errMsg == "" {
				require.NoError(t, verdict.Err())
				require.Equal(t, tt.expHeader, header.Get("Authorization"))
				require.JSONEq(t, tt.expJSON, string(out))
			} else {
				require.Error(t, verdict.Err())
				require.Contains(t, verdict.Err().Error(), tt.errMsg)
				require.Empty(t, out)
			}

			require.Equal(t, tt.retry, verdict.ShouldRetry())
		})
	}
}

func TestWebexRetryAfterDelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	notifier, err := New(
		&WebexConfig{
			HTTPConfig: &commoncfg.HTTPClientConfig{},
			APIURL:     &amcommoncfg.URL{URL: u},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := notify.WithGroupKey(context.Background(), "1")
	alrt := alert.New(model.Alert{
		Labels:   model.LabelSet{"lbl1": "val1"},
		StartsAt: time.Now(),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Time{}, false)

	verdict := notifier.Notify(ctx, alrt)

	require.True(t, verdict.ShouldRetry())
	require.Error(t, verdict.Err())
	require.Equal(t, 1*time.Second, verdict.Delay())
}

func TestWebexFailureReason(t *testing.T) {
	for _, tc := range []struct {
		name           string
		statusCode     int
		expectedReason notify.Reason
	}{
		{
			name:           "client error",
			statusCode:     http.StatusBadRequest,
			expectedReason: notify.ClientErrorReason,
		},
		{
			name:           "server error",
			statusCode:     http.StatusInternalServerError,
			expectedReason: notify.ServerErrorReason,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			notifier, err := New(
				&WebexConfig{
					HTTPConfig: &commoncfg.HTTPClientConfig{},
					APIURL:     &amcommoncfg.URL{URL: u},
				},
				test.CreateTmpl(t),
				promslog.NewNopLogger(),
			)
			require.NoError(t, err)

			ctx := notify.WithGroupKey(context.Background(), "1")
			alrt := alert.New(model.Alert{
				Labels:   model.LabelSet{"lbl1": "val1"},
				StartsAt: time.Now(),
				EndsAt:   time.Now().Add(time.Hour),
			}, time.Time{}, false)

			verdict := notifier.Notify(ctx, alrt)
			require.Error(t, verdict.Err())
			require.Equal(t, tc.expectedReason, verdict.Reason())
		})
	}
}

// TestWebexTruncatesMultiByteMessage sends a message that is over
// maxMessageSize in bytes while holding fewer runes than that.
func TestWebexTruncatesMultiByteMessage(t *testing.T) {
	var out []byte
	readErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var err error
		out, err = io.ReadAll(r.Body)
		readErr <- err
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	notifier, err := New(
		&WebexConfig{
			HTTPConfig: &commoncfg.HTTPClientConfig{},
			APIURL:     &amcommoncfg.URL{URL: u},
			Message:    "{{ .CommonAnnotations.description }}",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	// 3720 Cyrillic characters are 7440 bytes, one byte over the limit.
	description := strings.Repeat("д", 3720)
	require.Greater(t, len(description), maxMessageSize)
	require.Less(t, len([]rune(description)), maxMessageSize)

	ctx := notify.WithGroupKey(context.Background(), "1")
	verdict := notifier.Notify(ctx, alert.New(model.Alert{
		Labels:      model.LabelSet{"lbl1": "val1"},
		Annotations: model.LabelSet{"description": model.LabelValue(description)},
		StartsAt:    time.Now(),
		EndsAt:      time.Now().Add(time.Hour),
	}, time.Time{}, false))
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())
	require.NoError(t, <-readErr)

	var w webhook
	require.NoError(t, json.Unmarshal(out, &w))
	require.LessOrEqual(t, len(w.Markdown), maxMessageSize)
	require.True(t, strings.HasPrefix(description, strings.TrimSuffix(w.Markdown, "…")))
}

func TestWebexInvalidUTF8StaysWithinLimit(t *testing.T) {
	t.Parallel()

	for name, message := range map[string]string{
		"exactly at the limit": "\xff" + strings.Repeat("a", maxMessageSize-1),
		"over the limit":       "\xff" + strings.Repeat("a", maxMessageSize),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			received := make(chan webhook, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				var w webhook
				if err := json.NewDecoder(r.Body).Decode(&w); err != nil {
					http.Error(rw, err.Error(), http.StatusBadRequest)
					return
				}
				received <- w
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			notifier, err := New(
				&WebexConfig{
					HTTPConfig: &commoncfg.HTTPClientConfig{},
					APIURL:     &amcommoncfg.URL{URL: u},
					Message:    message,
				},
				test.CreateTmpl(t),
				promslog.NewNopLogger(),
			)
			require.NoError(t, err)

			ctx := notify.WithGroupKey(context.Background(), "1")
			require.NoError(t, notifier.Notify(ctx).Err())
			require.LessOrEqual(t, len((<-received).Markdown), maxMessageSize)
		})
	}
}
