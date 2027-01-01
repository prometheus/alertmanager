// Copyright 2019 Prometheus Team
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

package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/alertmanager/alert"
	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/notify/test"
)

func TestWebhookRetry(t *testing.T) {
	notifier, err := New(
		&WebhookConfig{
			URL:        amcommoncfg.SecretTemplateURL("http://example.com"),
			HTTPConfig: &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	if err != nil {
		require.NoError(t, err)
	}

	t.Run("test retry status code", func(t *testing.T) {
		for statusCode, expected := range test.RetryTests(test.DefaultRetryCodes()) {
			actual, _ := notifier.retrier.Check(statusCode, nil)
			require.Equal(t, expected, actual, "error on status %d", statusCode)
		}
	})

	t.Run("test retry error details", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			body   io.Reader

			exp string
		}{
			{
				status: http.StatusBadRequest,
				body: bytes.NewBuffer([]byte(
					`{"status":"invalid event"}`,
				)),

				exp: fmt.Sprintf(`unexpected status code %d: {"status":"invalid event"}`, http.StatusBadRequest),
			},
			{
				status: http.StatusBadRequest,

				exp: fmt.Sprintf(`unexpected status code %d`, http.StatusBadRequest),
			},
		} {
			t.Run("", func(t *testing.T) {
				_, err = notifier.retrier.Check(tc.status, tc.body)
				require.Equal(t, tc.exp, err.Error())
			})
		}
	})
}

func TestWebhookTruncateAlerts(t *testing.T) {
	alerts := make([]*alert.Alert, 10)

	truncatedAlerts, numTruncated := truncateAlerts(0, alerts)
	require.Len(t, truncatedAlerts, 10)
	require.EqualValues(t, 0, numTruncated)

	truncatedAlerts, numTruncated = truncateAlerts(4, alerts)
	require.Len(t, truncatedAlerts, 4)
	require.EqualValues(t, 6, numTruncated)

	truncatedAlerts, numTruncated = truncateAlerts(100, alerts)
	require.Len(t, truncatedAlerts, 10)
	require.EqualValues(t, 0, numTruncated)
}

func TestWebhookRedactedURL(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	secret := "secret"
	notifier, err := New(
		&WebhookConfig{
			URL:        amcommoncfg.SecretTemplateURL(u.String()),
			HTTPConfig: &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, secret)
}

func TestWebhookReadingURLFromFile(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	f, err := os.CreateTemp(t.TempDir(), "webhook_url")
	require.NoError(t, err, "creating temp file failed")
	_, err = f.WriteString(u.String() + "\n")
	require.NoError(t, err, "writing to temp file failed")

	notifier, err := New(
		&WebhookConfig{
			URLFile:    f.Name(),
			HTTPConfig: &commoncfg.HTTPClientConfig{},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, u.String())
}

func TestWebhookURLTemplating(t *testing.T) {
	var calledURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calledURL = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tests := []struct {
		name           string
		url            string
		groupLabels    model.LabelSet
		alertLabels    model.LabelSet
		expectError    bool
		expectedErrMsg string
		expectedPath   string
	}{
		{
			name:         "templating with alert labels",
			url:          srv.URL + "/{{ .GroupLabels.alertname }}/{{ .CommonLabels.severity }}",
			groupLabels:  model.LabelSet{"alertname": "TestAlert"},
			alertLabels:  model.LabelSet{"alertname": "TestAlert", "severity": "critical"},
			expectError:  false,
			expectedPath: "/TestAlert/critical",
		},
		{
			name:           "invalid template field",
			url:            srv.URL + "/{{ .InvalidField }}",
			groupLabels:    model.LabelSet{"alertname": "TestAlert"},
			alertLabels:    model.LabelSet{"alertname": "TestAlert"},
			expectError:    true,
			expectedErrMsg: "failed to template webhook URL",
		},
		{
			name:           "template renders to empty string",
			url:            "{{ if .CommonLabels.nonexistent }}http://example.com{{ end }}",
			groupLabels:    model.LabelSet{"alertname": "TestAlert"},
			alertLabels:    model.LabelSet{"alertname": "TestAlert"},
			expectError:    true,
			expectedErrMsg: "webhook URL is empty after templating",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calledURL = "" // Reset for each test

			notifier, err := New(
				&WebhookConfig{
					URL:        amcommoncfg.SecretTemplateURL(tc.url),
					HTTPConfig: &commoncfg.HTTPClientConfig{},
				},
				test.CreateTmpl(t),
				promslog.NewNopLogger(),
			)
			require.NoError(t, err)

			ctx := context.Background()
			ctx = notify.WithGroupKey(ctx, "test-group")
			if tc.groupLabels != nil {
				ctx = notify.WithGroupLabels(ctx, tc.groupLabels)
			}

			alerts := []*alert.Alert{
				alert.New(model.Alert{
					Labels:   tc.alertLabels,
					StartsAt: time.Now(),
					EndsAt:   time.Now().Add(time.Hour),
				}, time.Time{}, false),
			}

			verdict := notifier.Notify(ctx, alerts...)

			if tc.expectError {
				require.Error(t, verdict.Err())
				require.Contains(t, verdict.Err().Error(), tc.expectedErrMsg)
			} else {
				require.NoError(t, verdict.Err())
				require.Equal(t, tc.expectedPath, calledURL)
			}
		})
	}
}

type roundTripFunc func(req *http.Request) *http.Response

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

// TestWebhookDefaultPayload tests that the default payload sent by the webhook notifier matches
// the behaviour before introducing templating.
func TestWebhookDefaultPayload(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")
	ctx = notify.WithAggregationID(ctx, "aggregation-1")
	data := notify.GetTemplateData(ctx, tmpl, alerts, promslog.NewNopLogger())

	msg := &Message{
		Version:  "4",
		Data:     data,
		GroupKey: "{}:{alertname=\"test1\"}",
	}

	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(msg)
	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t, buf.String(), string(capturedPayload))
	require.Contains(t, string(capturedPayload), `"aggregation":"aggregation-1"`)
}

// TestWebhookReceiverNameWithRegexCharacters checks both sides of the receiver
// name handling: the v4 payload carries the literal name, while the default
// Alertmanager dashboard link still escapes it for the regex receiver filter.
func TestWebhookReceiverNameWithRegexCharacters(t *testing.T) {
	const receiver = "R&D + Ops [A]."

	var capturedPayload []byte
	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, receiver)
	data := notify.GetTemplateData(ctx, tmpl, alerts, promslog.NewNopLogger())
	require.Equal(t, receiver, data.Receiver)

	notifier, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	notifier.client.Transport = mockTransport
	require.NoError(t, notifier.Notify(ctx, alerts...).Err())

	var payload struct {
		Receiver string `json:"receiver"`
	}
	require.NoError(t, json.Unmarshal(capturedPayload, &payload))
	require.Equal(t, receiver, payload.Receiver)

	link, err := tmpl.ExecuteTextString(`{{ template "__alertmanagerURL" . }}`, data)
	require.NoError(t, err)
	_, query, found := strings.Cut(link, "?")
	require.True(t, found)
	values, err := url.ParseQuery(query)
	require.NoError(t, err)

	filter, err := regexp.Compile("^(?:" + values.Get("receiver") + ")$")
	require.NoError(t, err)
	require.True(t, filter.MatchString(receiver))
	require.False(t, filter.MatchString("R&D + Ops A"))
}

func TestWebhookCustomPayloadMap(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		Payload: map[string]any{
			"custom":       `some custom content`,
			"commonLabels": "{{ .CommonLabels  | toJson }}",
		},
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")

	expectedContent := map[string]any{
		"custom":       `some custom content`,
		"commonLabels": map[string]string{"alertname": "TestAlert"},
	}

	var expected bytes.Buffer
	json.NewEncoder(&expected).Encode(expectedContent)
	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t, expected.String(), string(capturedPayload))
}

func TestWebhookCustomPayloadList(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	var payload any
	err = yaml.Unmarshal([]byte(`
- custom: some custom content
  commonLabels: "{{ .CommonLabels | toJson }}"
  commonAnnotations: "{{ .CommonAnnotations | toJson }}"
- foo: bar
`), &payload)
	require.NoError(t, err)

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		Payload:    payload,
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")

	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t,
		"[{\"commonAnnotations\":{\"summary\":\"Test summary\"},\"commonLabels\":{\"alertname\":\"TestAlert\"},\"custom\":\"some custom content\"},{\"foo\":\"bar\"}]",
		string(capturedPayload),
	)
}

func TestWebhookCustomPayloadStringList(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	payload := `
- commonLabels: {{ .CommonLabels | toJson }}
- foo: bar
`

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		Payload:    payload,
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")

	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t,
		"[{\"commonLabels\":{\"alertname\":\"TestAlert\"}},{\"foo\":\"bar\"}]",
		string(capturedPayload),
	)
}

func TestWebhookCustomPayloadString(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	payload := `
{{- $res := list -}}
{{- range .Alerts -}}
{{- $data := dict "foo" "bar" "commonLabels" .Labels -}}
{{- $res = append  $res $data -}}
{{- end -}}
{{ toJson $res }}
`
	require.NoError(t, err)

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		Payload:    payload,
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"alertname": "TestAlert"},
			Annotations:  model.LabelSet{"summary": "Test summary"},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")

	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t,
		"[{\"commonLabels\":{\"alertname\":\"TestAlert\"},\"foo\":\"bar\"}]",
		string(capturedPayload),
	)
}

// TestWebhookCustomPayloadPreservesYAMLLikeStrings is a regression test for #5302.
// Label/annotation values that look like YAML (e.g. ending with a colon, or that
// resemble numbers, booleans or null) must be sent verbatim and not reinterpreted.
func TestWebhookCustomPayloadPreservesYAMLLikeStrings(t *testing.T) {
	var capturedPayload []byte

	mockTransport := roundTripFunc(func(req *http.Request) *http.Response {
		var err error
		capturedPayload, err = io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}
	})

	u, err := url.Parse("http://localhost")
	require.NoError(t, err)

	payload := `
{{- $res := list -}}
{{- range .Alerts -}}
{{- $res = append $res .Labels -}}
{{- end -}}
{{ toJson $res }}
`

	conf := &WebhookConfig{
		URL:        amcommoncfg.SecretTemplateURL(u.String()),
		HTTPConfig: &commoncfg.HTTPClientConfig{},
		Payload:    payload,
	}

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "test1",
				"id":        "value1:",
				"num":       "123",
				"truthy":    "true",
				"empty":     "null",
			},
			StartsAt:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			EndsAt:       time.Date(2020, 1, 1, 1, 0, 0, 0, time.UTC),
			GeneratorURL: "http://generator.url",
		}, time.Time{}, false),
	}
	tmpl := test.CreateTmpl(t)
	ctx := notify.WithGroupKey(context.Background(), "{}:{alertname=\"test1\"}")
	ctx = notify.WithReceiverName(ctx, "test_receiver")

	n, err := New(conf, tmpl, promslog.NewNopLogger())
	require.NoError(t, err)
	n.client.Transport = mockTransport
	require.NoError(t, n.Notify(ctx, alerts...).Err())

	require.NotEmpty(t, capturedPayload)
	require.JSONEq(t,
		`[{"alertname":"test1","id":"value1:","num":"123","truthy":"true","empty":"null"}]`,
		string(capturedPayload),
	)
}
