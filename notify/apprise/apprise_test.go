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

package apprise

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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

// request holds what the fake Apprise Server received.
type request struct {
	method      string
	path        string
	user        string
	password    string
	contentType string
	msg         Message
}

// newServer starts a fake Apprise Server which replies with the given status and body.
func newServer(t *testing.T, status int, body string) (*url.URL, chan request) {
	t.Helper()
	received := make(chan request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := request{method: r.Method, path: r.URL.EscapedPath(), contentType: r.Header.Get("Content-Type")}
		req.user, req.password, _ = r.BasicAuth()
		if err := json.NewDecoder(r.Body).Decode(&req.msg); err != nil {
			t.Errorf("decoding the request failed: %s", err)
		}
		received <- req
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u, received
}

// newConfig returns the default configuration pointing at the given server.
func newConfig(u *url.URL) *AppriseConfig {
	conf := DefaultAppriseConfig
	conf.URL = &amcommoncfg.SecretURL{URL: u}
	conf.ConfigID = "my-config"
	conf.HTTPConfig = &commoncfg.HTTPClientConfig{}
	return &conf
}

func newNotifier(t *testing.T, conf *AppriseConfig) *Notifier {
	t.Helper()
	notifier, err := New(conf, test.CreateTmpl(t), promslog.NewNopLogger())
	require.NoError(t, err)
	return notifier
}

func firingAlert() *alert.Alert {
	return alert.New(model.Alert{
		Labels:      model.LabelSet{"alertname": "DiskFull", "team": "devops"},
		Annotations: model.LabelSet{"summary": `"/var" is <95%> & rising`},
		StartsAt:    time.Now(),
		EndsAt:      time.Now().Add(time.Hour),
	}, time.Time{}, false)
}

func resolvedAlert() *alert.Alert {
	return alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "DiskFull"},
		StartsAt: time.Now().Add(-2 * time.Hour),
		EndsAt:   time.Now().Add(-time.Hour),
	}, time.Time{}, false)
}

func groupContext() context.Context {
	ctx := notify.WithGroupKey(context.Background(), "1")
	return notify.WithGroupLabels(ctx, model.LabelSet{"alertname": "DiskFull"})
}

func TestAppriseRetry(t *testing.T) {
	t.Parallel()
	notifier := newNotifier(t, newConfig(&url.URL{Scheme: "https", Host: "apprise.example.com"}))
	retryCodes := append(test.DefaultRetryCodes(), http.StatusTooManyRequests)

	for statusCode, expected := range test.RetryTests(retryCodes) {
		actual, _ := notifier.retrier.Check(statusCode, nil)
		require.Equal(t, expected, actual, "error on status %d", statusCode)
	}
}

func TestAppriseInvalidHTTPConfig(t *testing.T) {
	t.Parallel()
	conf := newConfig(&url.URL{Scheme: "https", Host: "apprise.example.com"})
	conf.HTTPConfig.TLSConfig.CAFile = filepath.Join(t.TempDir(), "missing")

	_, err := New(conf, test.CreateTmpl(t), promslog.NewNopLogger())
	require.Error(t, err)
}

func TestAppriseRedactedURL(t *testing.T) {
	t.Parallel()
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	test.AssertNotifyLeaksNoSecret(ctx, t, newNotifier(t, newConfig(u)), "my-config", u.String())
}

func TestAppriseConnectionError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	srv.Close()

	verdict := newNotifier(t, newConfig(u)).Notify(groupContext(), firingAlert())
	require.Error(t, verdict.Err())
	require.True(t, verdict.ShouldRetry())
	require.Equal(t, notify.RequestErrorReason, verdict.Reason())
}

func TestAppriseConfigIDFromFile(t *testing.T) {
	t.Parallel()
	u, received := newServer(t, http.StatusOK, "")
	conf := newConfig(u)
	conf.ConfigID = ""
	conf.ConfigIDFile = filepath.Join(t.TempDir(), "config_id")
	require.NoError(t, os.WriteFile(conf.ConfigIDFile, []byte("file-config\n"), 0o600))

	require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())
	require.Equal(t, "/notify/file-config", (<-received).path)
}

func TestAppriseFiringAlert(t *testing.T) {
	t.Parallel()
	u, received := newServer(t, http.StatusOK, "")

	verdict := newNotifier(t, newConfig(u)).Notify(groupContext(), firingAlert())
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())

	req := <-received
	require.Equal(t, http.MethodPost, req.method)
	require.Equal(t, "/notify/my-config", req.path)
	require.Equal(t, "application/json", req.contentType)
	require.Empty(t, req.user)
	require.Equal(t, "[FIRING:1] DiskFull (devops)", req.msg.Title)
	require.Contains(t, req.msg.Body, "Alerts Firing:")
	require.Contains(t, req.msg.Body, `"/var" is <95%> & rising`)
	require.Equal(t, "failure", req.msg.Type)
	require.Equal(t, "text", req.msg.Format)
	require.Empty(t, req.msg.Tag)
}

func TestAppriseResolvedAlert(t *testing.T) {
	t.Parallel()
	u, received := newServer(t, http.StatusOK, "")

	require.NoError(t, newNotifier(t, newConfig(u)).Notify(groupContext(), resolvedAlert()).Err())

	req := <-received
	require.Equal(t, "[RESOLVED] DiskFull", req.msg.Title)
	require.Contains(t, req.msg.Body, "Alerts Resolved:")
	require.Equal(t, "success", req.msg.Type)
}

func TestAppriseServerPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		path     string
		configID commoncfg.Secret
		expected string
	}{
		{name: "no path", configID: "my-config", expected: "/notify/my-config"},
		{name: "trailing slash", path: "/", configID: "my-config", expected: "/notify/my-config"},
		{name: "sub path", path: "/apprise", configID: "my-config", expected: "/apprise/notify/my-config"},
		{name: "sub path with trailing slash", path: "/apprise/", configID: "my-config", expected: "/apprise/notify/my-config"},
		{name: "config id with spaces around it", configID: " my-config ", expected: "/notify/my-config"},
		{name: "escaped config id", configID: "../a?b", expected: "/notify/..%2Fa%3Fb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, received := newServer(t, http.StatusOK, "")
			u.Path = tt.path
			conf := newConfig(u)
			conf.ConfigID = tt.configID

			require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())
			require.Equal(t, tt.expected, (<-received).path)
		})
	}
}

func TestAppriseBasicAuth(t *testing.T) {
	t.Parallel()
	u, received := newServer(t, http.StatusOK, "")
	conf := newConfig(u)
	conf.HTTPConfig.BasicAuth = &commoncfg.BasicAuth{Username: "user", Password: "pass"}

	require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())

	req := <-received
	require.Equal(t, "user", req.user)
	require.Equal(t, "pass", req.password)
}

func TestAppriseTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		tags     string
		expected string
	}{
		{name: "plain", tags: "devops, admin", expected: "devops, admin"},
		{name: "templated", tags: " {{ .CommonLabels.team }} ", expected: "devops"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, received := newServer(t, http.StatusOK, "")
			conf := newConfig(u)
			conf.Tags = tt.tags

			require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())
			require.Equal(t, tt.expected, (<-received).msg.Tag)
		})
	}
}

func TestAppriseMessageFormat(t *testing.T) {
	t.Parallel()
	const message = "<b>{{ .CommonAnnotations.summary }}</b>"
	tests := []struct {
		format   string
		expected string
	}{
		{format: "text", expected: `<b>"/var" is <95%> & rising</b>`},
		{format: "markdown", expected: `<b>"/var" is <95%> & rising</b>`},
		{format: "html", expected: "<b>&#34;/var&#34; is &lt;95%&gt; &amp; rising</b>"},
	}
	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			t.Parallel()
			u, received := newServer(t, http.StatusOK, "")
			conf := newConfig(u)
			conf.Format = tt.format
			conf.Title = "{{ .CommonAnnotations.summary }}"
			conf.Message = message

			require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())

			req := <-received
			require.Equal(t, tt.format, req.msg.Format)
			require.Equal(t, tt.expected, req.msg.Body)
			// The title is always plain text.
			require.Equal(t, `"/var" is <95%> & rising`, req.msg.Title)
		})
	}
}

func TestAppriseEmptyMessage(t *testing.T) {
	t.Parallel()
	u, received := newServer(t, http.StatusOK, "")
	conf := newConfig(u)
	conf.Message = " \n"

	require.NoError(t, newNotifier(t, conf).Notify(groupContext(), firingAlert()).Err())
	require.Equal(t, "(no details)", (<-received).msg.Body)
}

func TestAppriseErrorResponse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		retry  bool
		reason notify.Reason
	}{
		{
			name:   "service not notified",
			status: http.StatusFailedDependency,
			body:   `{"error":"One or more notification could not be sent","details":[]}`,
			reason: notify.ClientErrorReason,
		},
		{
			name:   "unknown config id",
			status: http.StatusNotFound,
			body:   `{"error": "There was no configuration found"}`,
			reason: notify.ClientErrorReason,
		},
		{
			name:   "login refused",
			status: http.StatusUnauthorized,
			reason: notify.AuthErrorReason,
		},
		{
			name:   "too many requests",
			status: http.StatusTooManyRequests,
			retry:  true,
			reason: notify.RateLimitedReason,
		},
		{
			name:   "server unavailable",
			status: http.StatusServiceUnavailable,
			retry:  true,
			reason: notify.ServerErrorReason,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, _ := newServer(t, tt.status, tt.body)

			verdict := newNotifier(t, newConfig(u)).Notify(groupContext(), firingAlert())
			require.ErrorContains(t, verdict.Err(), tt.body)
			require.Equal(t, tt.retry, verdict.ShouldRetry())
			require.Equal(t, tt.reason, verdict.Reason())
		})
	}
}

func TestAppriseErrorPageNotLogged(t *testing.T) {
	t.Parallel()
	u, _ := newServer(t, http.StatusNotFound, `<a href="/notify/my-config?theme=dark">Not found</a>`)

	err := newNotifier(t, newConfig(u)).Notify(groupContext(), firingAlert()).Err()
	require.EqualError(t, err, "unexpected status code 404")
}

func TestAppriseNothingSentOnError(t *testing.T) {
	t.Parallel()
	emptyFile := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(emptyFile, []byte("\n"), 0o600))

	tests := []struct {
		name     string
		ctx      context.Context
		change   func(*AppriseConfig)
		expected string
		reason   notify.Reason
	}{
		{
			name:     "missing group key",
			ctx:      context.Background(),
			change:   func(*AppriseConfig) {},
			expected: "group key missing",
			reason:   notify.MissingContextReason,
		},
		{
			name: "missing config id file",
			change: func(c *AppriseConfig) {
				c.ConfigID = ""
				c.ConfigIDFile = emptyFile + "-missing"
			},
			expected: "read config_id_file",
			reason:   notify.FileReadErrorReason,
		},
		{
			name: "empty config id file",
			change: func(c *AppriseConfig) {
				c.ConfigID = ""
				c.ConfigIDFile = emptyFile
			},
			expected: "config_id is empty or invalid",
			reason:   notify.ConfigErrorReason,
		},
		{
			name:     "blank config id",
			change:   func(c *AppriseConfig) { c.ConfigID = " " },
			expected: "config_id is empty or invalid",
			reason:   notify.ConfigErrorReason,
		},
		{
			name:     "single dot config id",
			change:   func(c *AppriseConfig) { c.ConfigID = "." },
			expected: "config_id is empty or invalid",
			reason:   notify.ConfigErrorReason,
		},
		{
			name:     "double dot config id",
			change:   func(c *AppriseConfig) { c.ConfigID = ".." },
			expected: "config_id is empty or invalid",
			reason:   notify.ConfigErrorReason,
		},
		{
			name:     "bad title template",
			change:   func(c *AppriseConfig) { c.Title = "{{ .Missing }}" },
			expected: "failed to render templates",
			reason:   notify.TemplateErrorReason,
		},
		{
			name:     "bad type template",
			change:   func(c *AppriseConfig) { c.Type = "{{ .Missing }}" },
			expected: "failed to render templates",
			reason:   notify.TemplateErrorReason,
		},
		{
			name:     "bad message template",
			change:   func(c *AppriseConfig) { c.Message = "{{" },
			expected: "failed to render templates",
			reason:   notify.TemplateErrorReason,
		},
		{
			name: "bad html message template",
			change: func(c *AppriseConfig) {
				c.Format = "html"
				c.Message = "{{ .Missing }}"
			},
			expected: "failed to render templates",
			reason:   notify.TemplateErrorReason,
		},
		{
			name:     "tags empty after templating",
			change:   func(c *AppriseConfig) { c.Tags = "{{ .CommonLabels.missing }}" },
			expected: "tags is empty after templating",
			reason:   notify.ConfigErrorReason,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, received := newServer(t, http.StatusOK, "")
			conf := newConfig(u)
			tt.change(conf)
			ctx := tt.ctx
			if ctx == nil {
				ctx = groupContext()
			}

			verdict := newNotifier(t, conf).Notify(ctx, firingAlert())
			require.ErrorContains(t, verdict.Err(), tt.expected)
			require.False(t, verdict.ShouldRetry())
			require.Equal(t, tt.reason, verdict.Reason())
			require.Empty(t, received)
		})
	}
}
