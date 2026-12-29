// Copyright 2021 Prometheus Team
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

package discord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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

// This is a test URL that has been modified to not be valid.
var testWebhookURL, _ = url.Parse("https://discord.com/api/webhooks/971139602272503183/78ZWZ4V3xwZUBKRFF-G9m1nRtDtNTChl_WzW6Q4kxShjSB02oLSiPTPa8TS2tTGO9EYf")

// TestDiscordRetry checks that the notifier retries on 5xx and on HTTP 429, and
// treats every other status code as a permanent failure.
func TestDiscordRetry(t *testing.T) {
	notifier, err := New(
		&DiscordConfig{
			WebhookURL: &amcommoncfg.SecretURL{URL: testWebhookURL},
			HTTPConfig: &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	retryCodes := append(test.DefaultRetryCodes(), http.StatusTooManyRequests)
	for statusCode, expected := range test.RetryTests(retryCodes) {
		actual, _ := notifier.retrier.Check(statusCode, nil)
		require.Equal(t, expected, actual, "retry - error on status %d", statusCode)
	}
}

func TestDiscordTemplating(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dec := json.NewDecoder(r.Body)
		out := make(map[string]any)
		err := dec.Decode(&out)
		if err != nil {
			panic(err)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	for _, tc := range []struct {
		title string
		cfg   *DiscordConfig

		retry  bool
		errMsg string
	}{
		{
			title: "full-blown message",
			cfg: &DiscordConfig{
				Title:   `{{ template "discord.default.title" . }}`,
				Message: `{{ template "discord.default.message" . }}`,
			},
			retry: false,
		},
		{
			title: "title with templating errors",
			cfg: &DiscordConfig{
				Title: "{{ ",
			},
			errMsg: "template: :1: unclosed action",
		},
		{
			title: "message with templating errors",
			cfg: &DiscordConfig{
				Title:   `{{ template "discord.default.title" . }}`,
				Message: "{{ ",
			},
			errMsg: "template: :1: unclosed action",
		},
		{
			title: "color with templating errors",
			cfg: &DiscordConfig{
				Color: "{{ ",
			},
			errMsg: "template: :1: unclosed action",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			tc.cfg.WebhookURL = &amcommoncfg.SecretURL{URL: u}
			tc.cfg.HTTPConfig = &commoncfg.HTTPClientConfig{}
			pd, err := New(tc.cfg, test.CreateTmpl(t), promslog.NewNopLogger())
			require.NoError(t, err)

			ctx := context.Background()
			ctx = notify.WithGroupKey(ctx, "1")

			verdict := pd.Notify(ctx, []*alert.Alert{
				alert.New(model.Alert{
					Labels: model.LabelSet{
						"lbl1": "val1",
					},
					StartsAt: time.Now(),
					EndsAt:   time.Now().Add(time.Hour),
				}, time.Time{}, false),
			}...)
			if tc.errMsg == "" {
				require.NoError(t, verdict.Err())
			} else {
				require.Error(t, verdict.Err())
				require.Contains(t, verdict.Err().Error(), tc.errMsg)
			}
			require.Equal(t, tc.retry, verdict.ShouldRetry())
		})
	}
}

func TestDiscordFailureReason(t *testing.T) {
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
				&DiscordConfig{
					WebhookURL: &amcommoncfg.SecretURL{URL: u},
					HTTPConfig: &commoncfg.HTTPClientConfig{},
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

func TestDiscordRedactedURL(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	secret := "secret"
	notifier, err := New(
		&DiscordConfig{
			WebhookURL: &amcommoncfg.SecretURL{URL: u},
			HTTPConfig: &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, secret)
}

func TestDiscordReadingURLFromFile(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	f, err := os.CreateTemp(t.TempDir(), "webhook_url")
	require.NoError(t, err, "creating temp file failed")
	_, err = f.WriteString(u.String() + "\n")
	require.NoError(t, err, "writing to temp file failed")

	notifier, err := New(
		&DiscordConfig{
			WebhookURLFile: f.Name(),
			HTTPConfig:     &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, u.String())
}

func TestDiscord_Notify(t *testing.T) {
	// Create a fake HTTP server to simulate the Discord webhook
	var resp string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the request as a string
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err, "reading request body failed")
		// Store the request body in the response
		resp = string(body)

		w.WriteHeader(http.StatusOK)
	}))

	// Create a temporary file to simulate the WebhookURLFile
	tempFile, err := os.CreateTemp(t.TempDir(), "webhook_url")
	require.NoError(t, err)

	// Write the fake webhook URL to the temp file
	_, err = tempFile.WriteString(srv.URL)
	require.NoError(t, err)

	// Create a DiscordConfig with the WebhookURLFile set
	cfg := &DiscordConfig{
		WebhookURLFile: tempFile.Name(),
		HTTPConfig:     &commoncfg.HTTPClientConfig{},
		Title:          "Test Title",
		Message:        "Test Message",
		Content:        "Test Content",
		Username:       "Test Username",
		AvatarURL:      "http://example.com/avatar.png",
	}

	// Create a new Discord notifier
	notifier, err := New(cfg, test.CreateTmpl(t), promslog.NewNopLogger())
	require.NoError(t, err)

	// Create a context and alerts
	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")
	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels: model.LabelSet{
				"lbl1": "val1",
			},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Time{}, false),
	}

	// Call the Notify method
	verdict := notifier.Notify(ctx, alerts...)
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())

	require.JSONEq(t, `{"content":"Test Content","embeds":[{"title":"Test Title","description":"Test Message","color":10038562}],"username":"Test Username","avatar_url":"http://example.com/avatar.png"}`, resp)
}

func TestDiscordColor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		title    string
		color    string
		resolved bool
		expected int
	}{
		{
			title:    "default template",
			color:    defaultDiscordConfig.Color,
			resolved: true,
			expected: colorGreen,
		},
		{
			title:    "name from labels",
			color:    `{{ if eq .CommonLabels.severity "warning" }}yellow{{ end }}`,
			expected: 0xF1C40F,
		},
		{
			title:    "hex with surrounding whitespace",
			color:    " #e74c3c\n",
			expected: 0xE74C3C,
		},
		{
			title:    "name ignores case",
			color:    "Yellow",
			expected: 0xF1C40F,
		},
		{
			title:    "invalid falls back to status color",
			color:    "#FFF",
			resolved: true,
			expected: colorGreen,
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()
			var payload webhook
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			}))
			t.Cleanup(srv.Close)
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			notifier, err := New(&DiscordConfig{
				WebhookURL: &amcommoncfg.SecretURL{URL: u},
				HTTPConfig: &commoncfg.HTTPClientConfig{},
				Color:      tc.color,
			}, test.CreateTmpl(t), promslog.NewNopLogger())
			require.NoError(t, err)

			endsAt := time.Now().Add(time.Hour)
			if tc.resolved {
				endsAt = time.Now().Add(-time.Minute)
			}
			verdict := notifier.Notify(notify.WithGroupKey(context.Background(), "1"), alert.New(model.Alert{
				Labels:   model.LabelSet{"severity": "warning"},
				StartsAt: time.Now().Add(-time.Hour),
				EndsAt:   endsAt,
			}, time.Time{}, false))
			require.NoError(t, verdict.Err())
			require.Equal(t, tc.expected, payload.Embeds[0].Color)
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingReadCloser struct {
	reader    io.Reader
	bytesRead int
	eof       bool
	closed    bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.bytesRead += n
	if errors.Is(err, io.EOF) {
		r.eof = true
	}
	return n, err
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

// TestDiscordDrainsAndClosesResponseBody verifies that Notify drains and closes
// the HTTP response body for both successful and error responses.
func TestDiscordDrainsAndClosesResponseBody(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
		wantErr    bool
		wantRetry  bool
	}{
		{
			name:       "success response",
			statusCode: http.StatusOK,
			body:       `{"id":"123"}`,
			wantErr:    false,
			wantRetry:  false,
		},
		{
			name:       "client error response",
			statusCode: http.StatusBadRequest,
			body:       `{"message":"bad request"}`,
			wantErr:    true,
			wantRetry:  false,
		},
		{
			name:       "server error response",
			statusCode: http.StatusInternalServerError,
			body:       `{"message":"internal error"}`,
			wantErr:    true,
			wantRetry:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body := &trackingReadCloser{reader: strings.NewReader(tc.body)}
			notifier, err := New(
				&DiscordConfig{
					WebhookURL: &amcommoncfg.SecretURL{URL: testWebhookURL},
					HTTPConfig: &commoncfg.HTTPClientConfig{},
				},
				test.CreateTmpl(t),
				promslog.NewNopLogger(),
			)
			require.NoError(t, err)
			notifier.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.statusCode,
					Body:       body,
					Header:     make(http.Header),
				}, nil
			})

			ctx := notify.WithGroupKey(context.Background(), "1")
			alrt := alert.New(model.Alert{
				Labels:   model.LabelSet{"lbl1": "val1"},
				StartsAt: time.Now(),
				EndsAt:   time.Now().Add(time.Hour),
			}, time.Time{}, false)

			verdict := notifier.Notify(ctx, alrt)
			if tc.wantErr {
				require.Error(t, verdict.Err())
			} else {
				require.NoError(t, verdict.Err())
			}
			require.Equal(t, tc.wantRetry, verdict.ShouldRetry())
			require.Equal(t, len(tc.body), body.bytesRead)
			require.True(t, body.eof)
			require.True(t, body.closed)
		})
	}
}
