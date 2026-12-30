// Copyright 2025 Prometheus Team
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

package incidentio

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/prometheus/alertmanager/template"
)

func TestIncidentIORetry(t *testing.T) {
	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: &url.URL{Scheme: "https", Host: "example.com"}},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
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

func TestIncidentIORedactedURL(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, u.String())
}

func TestIncidentIOURLFromFile(t *testing.T) {
	ctx, u, fn := test.GetContextWithCancelingURL()
	defer fn()

	f, err := os.CreateTemp(t.TempDir(), "incidentio_test")
	require.NoError(t, err, "creating temp file failed")
	_, err = f.WriteString(u.String() + "\n")
	require.NoError(t, err, "writing to temp file failed")

	notifier, err := New(
		&IncidentioConfig{
			URLFile:          f.Name(),
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	test.AssertNotifyLeaksNoSecret(ctx, t, notifier, u.String())
}

func TestIncidentIOTruncateAlerts(t *testing.T) {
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

func TestIncidentIONotify(t *testing.T) {
	// Test regular notifications are correctly sent
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// Verify the content type header
			contentType := r.Header.Get("Content-Type")
			require.Equal(t, "application/json", contentType)

			// Decode the webhook payload
			var msg Message
			require.NoError(t, json.NewDecoder(r.Body).Decode(&msg))

			// Verify required fields
			require.Equal(t, "1", msg.Version)
			require.NotEmpty(t, msg.GroupKey)
			w.WriteHeader(http.StatusOK)
		},
	))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")

	alrt := alert.New(model.Alert{
		Labels: model.LabelSet{
			"alertname": "TestAlert",
			"severity":  "critical",
		},
		StartsAt: time.Now(),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Time{}, false)

	verdict := notifier.Notify(ctx, alrt)
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())
}

func TestIncidentIORetryScenarios(t *testing.T) {
	testCases := []struct {
		name                   string
		statusCode             int
		responseBody           []byte
		expectRetry            bool
		expectErrorMsgContains string
	}{
		{
			name:                   "success response",
			statusCode:             http.StatusOK,
			responseBody:           []byte(`{"status":"success"}`),
			expectRetry:            false,
			expectErrorMsgContains: "",
		},
		{
			name:                   "rate limit response",
			statusCode:             http.StatusTooManyRequests,
			responseBody:           []byte(`{"error":"rate limit exceeded","message":"Too many requests"}`),
			expectRetry:            true,
			expectErrorMsgContains: "rate limit exceeded",
		},
		{
			name:                   "server error response",
			statusCode:             http.StatusInternalServerError,
			responseBody:           []byte(`{"error":"internal error"}`),
			expectRetry:            true,
			expectErrorMsgContains: "internal error",
		},
		{
			name:                   "client error response",
			statusCode:             http.StatusBadRequest,
			responseBody:           []byte(`{"error":"invalid request","message":"Invalid payload format"}`),
			expectRetry:            false,
			expectErrorMsgContains: "invalid request",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.statusCode)
					w.Write(tc.responseBody)
				},
			))
			defer server.Close()

			u, err := url.Parse(server.URL)
			require.NoError(t, err)

			notifier, err := New(
				&IncidentioConfig{
					URL:              &amcommoncfg.URL{URL: u},
					HTTPConfig:       &commoncfg.HTTPClientConfig{},
					AlertSourceToken: "test-token",
				},
				test.CreateTmpl(t),
				promslog.NewNopLogger(),
			)
			require.NoError(t, err)

			ctx := context.Background()
			ctx = notify.WithGroupKey(ctx, "1")

			alrt := alert.New(model.Alert{
				Labels: model.LabelSet{
					"alertname": "TestAlert",
					"severity":  "critical",
				},
				StartsAt: time.Now(),
				EndsAt:   time.Now().Add(time.Hour),
			}, time.Time{}, false)

			verdict := notifier.Notify(ctx, alrt)
			if tc.expectErrorMsgContains == "" {
				require.NoError(t, verdict.Err())
			} else {
				require.Error(t, verdict.Err())
				require.Contains(t, verdict.Err().Error(), tc.expectErrorMsgContains)
			}
			require.Equal(t, tc.expectRetry, verdict.ShouldRetry())
		})
	}
}

func TestIncidentIOErrDetails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   io.Reader
		expect string
	}{
		{
			name:   "empty body",
			status: http.StatusBadRequest,
			body:   nil,
			expect: "",
		},
		{
			name:   "single error field",
			status: http.StatusBadRequest,
			body:   bytes.NewBufferString(`{"error":"Invalid request"}`),
			expect: "Invalid request",
		},
		{
			name:   "message and errors",
			status: http.StatusBadRequest,
			body:   bytes.NewBufferString(`{"message":"Validation failed","errors":["Field is required","Value too long"]}`),
			expect: "Validation failed: Field is required, Value too long",
		},
		{
			name:   "message and error",
			status: http.StatusTooManyRequests,
			body:   bytes.NewBufferString(`{"message":"Too many requests","error":"Rate limit exceeded"}`),
			expect: "Too many requests: Rate limit exceeded",
		},
		{
			name:   "invalid JSON",
			status: http.StatusBadRequest,
			body:   bytes.NewBufferString(`{invalid}`),
			expect: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := errDetails(tc.status, tc.body)
			if tc.expect == "" {
				require.Empty(t, result)
			} else {
				require.Contains(t, result, tc.expect)
			}
		})
	}
}

func TestIncidentIOPayloadTruncation(t *testing.T) {
	logger := promslog.NewNopLogger()

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: &url.URL{Scheme: "https", Host: "example.com"}},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		logger,
	)
	require.NoError(t, err)

	// Create a large annotation that will push payload over 512KB
	largeAnnotation := make([]byte, 100*1024) // 100KB per annotation
	for i := range largeAnnotation {
		largeAnnotation[i] = 'a' + byte(i%26)
	}
	largeAnnotationStr := string(largeAnnotation)

	// Create alerts with large annotations
	var alerts []*alert.Alert
	for i := range 10 { // 10 alerts * 100KB = 1MB total in annotations alone
		alrt := alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": model.LabelValue("TestAlert" + string(rune('0'+i))),
				"severity":  "critical",
				"job":       "test-job",
				"instance":  "test-instance",
				"env":       "production",
				"team":      "sre",
			},
			Annotations: model.LabelSet{
				"description": model.LabelValue(largeAnnotationStr),
				"runbook":     model.LabelValue(largeAnnotationStr),
				"summary":     model.LabelValue("This is a test alert with very large annotations"),
			},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Time{}, false)
		alerts = append(alerts, alrt)
	}

	// Create template data
	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "test-group")
	data := notify.GetTemplateData(ctx, test.CreateTmpl(t), alerts, logger)

	// Create message
	msg := &Message{
		Version:         "1",
		Data:            data,
		GroupKey:        "test-group",
		TruncatedAlerts: 1,
	}

	// Test encoding with truncation
	buf, err := notifier.encodeMessage(msg)
	require.NoError(t, err)

	// Verify the encoded message is under the size limit
	require.LessOrEqual(t, buf.Len(), maxPayloadSize, "Encoded message should be under maxPayloadSize after truncation")

	// Decode the message to verify truncation happened
	var decodedMsg Message
	err = json.NewDecoder(&buf).Decode(&decodedMsg)
	require.NoError(t, err)

	// Check that all but the first alert was dropped.
	require.Len(t, decodedMsg.Alerts, 1, "Only the first alert should be included after truncation")
	require.EqualValues(t, 10, decodedMsg.TruncatedAlerts)
}

func TestIncidentIOEncodeMessageEmptyAlertsExceedingLimit(t *testing.T) {
	t.Parallel()

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: &url.URL{Scheme: "https", Host: "example.com"}},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	msg := &Message{
		Version:  "1",
		Data:     &template.Data{},
		GroupKey: "test-group",
		Metadata: map[string]string{
			"payload": strings.Repeat("a", maxPayloadSize+1024),
		},
	}

	buf, err := notifier.encodeMessage(msg)
	require.NoError(t, err)

	var decodedMsg Message
	require.NoError(t, json.NewDecoder(&buf).Decode(&decodedMsg))
	require.Empty(t, decodedMsg.Alerts)
	require.EqualValues(t, 0, decodedMsg.TruncatedAlerts)
}

func TestIncidentIOPayloadTruncationWithLabelTruncation(t *testing.T) {
	// Test extreme case where even after annotation truncation, labels need to be truncated
	logger := promslog.NewNopLogger()

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: &url.URL{Scheme: "https", Host: "example.com"}},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		logger,
	)
	require.NoError(t, err)

	// Create many alerts with many labels to push size over limit even without annotations
	var alerts []*alert.Alert
	for i := range 100 { // Many alerts
		labels := model.LabelSet{
			"alertname": model.LabelValue("TestAlert" + string(rune('0'+i%10))),
			"severity":  "critical",
			"job":       "test-job",
			"instance":  "test-instance",
		}

		// Add many extra labels with long values
		for j := range 50 {
			labelName := model.LabelName("label_" + string(rune('a'+j%26)) + "_" + string(rune('0'+j/26)))
			labelValue := make([]byte, 1024) // 1KB per label value
			for k := range labelValue {
				labelValue[k] = 'x'
			}
			labels[labelName] = model.LabelValue(labelValue)
		}

		alrt := alert.New(model.Alert{
			Labels:   labels,
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Time{}, false)
		alerts = append(alerts, alrt)
	}

	// Create template data
	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "test-group")
	data := notify.GetTemplateData(ctx, test.CreateTmpl(t), alerts, logger)

	// Create message
	msg := &Message{
		Version:         "1",
		Data:            data,
		GroupKey:        "test-group",
		TruncatedAlerts: 0,
	}

	// Test encoding with truncation
	buf, err := notifier.encodeMessage(msg)
	require.NoError(t, err)

	// Verify the encoded message is under the size limit
	require.LessOrEqual(t, buf.Len(), maxPayloadSize, "Encoded message should be under maxPayloadSize after label truncation")

	// Decode the message to verify truncation happened
	var decodedMsg Message
	err = json.NewDecoder(&buf).Decode(&decodedMsg)
	require.NoError(t, err)

	// Since we have a lot of alerts with large labels, the encoding might have reduced the number of alerts
	// Check that we have fewer alerts if truncation occurred
	require.LessOrEqual(t, len(decodedMsg.Alerts), 100, "Number of alerts may have been reduced")

	// Check that essential labels are preserved in remaining alerts
	for _, alrt := range decodedMsg.Alerts {
		// Essential labels should be preserved
		require.Contains(t, alrt.Labels["alertname"], "TestAlert")
		require.Equal(t, "critical", alrt.Labels["severity"])
		require.Equal(t, "test-job", alrt.Labels["job"])
		require.Equal(t, "test-instance", alrt.Labels["instance"])

		// Check if labels were truncated (will have truncated_labels marker) or if we still have all labels
		if truncatedLabels, ok := alrt.Labels["truncated_labels"]; ok && truncatedLabels == "true" {
			// Non-essential labels should be removed
			for k := range alrt.Labels {
				if k != "alertname" &&
					k != "severity" &&
					k != "job" &&
					k != "instance" &&
					k != "truncated_labels" {
					t.Errorf("Found non-essential label %s that should have been truncated", k)
				}
			}
		}
	}
}

func TestIncidentIOMetadataEmpty(t *testing.T) {
	// When no metadata is configured, the field should be omitted from JSON.
	var receivedBody []byte
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			var err error
			receivedBody, err = io.ReadAll(r.Body)
			require.NoError(t, err)
			w.WriteHeader(http.StatusOK)
		},
	))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")

	alrt := alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "TestAlert"},
		StartsAt: time.Now(),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Time{}, false)

	verdict := notifier.Notify(ctx, alrt)
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())

	// Verify metadata field is not present in JSON
	var rawMsg map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(receivedBody, &rawMsg))
	_, hasMetadata := rawMsg["metadata"]
	require.False(t, hasMetadata, "metadata field should be omitted when not configured")
}

func TestIncidentIOMetadataStatic(t *testing.T) {
	// Static metadata values (no templates) should be passed through as-is.
	var receivedMsg Message
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&receivedMsg))
			w.WriteHeader(http.StatusOK)
		},
	))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
			Metadata: map[string]string{
				"environment": "production",
				"team":        "sre",
				"region":      "us-east-1",
			},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")

	alrt := alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "TestAlert"},
		StartsAt: time.Now(),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Time{}, false)

	verdict := notifier.Notify(ctx, alrt)
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())

	require.Equal(t, map[string]string{
		"environment": "production",
		"team":        "sre",
		"region":      "us-east-1",
	}, receivedMsg.Metadata)
}

func TestIncidentIOMetadataTemplated(t *testing.T) {
	// Metadata values using Go templates should be rendered with alert data.
	var receivedMsg Message
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&receivedMsg))
			w.WriteHeader(http.StatusOK)
		},
	))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
			Metadata: map[string]string{
				"severity":    "{{ .CommonLabels.severity }}",
				"alert_name":  "{{ .CommonLabels.alertname }}",
				"alert_count": "{{ len .Alerts }}",
				"status":      "{{ .Status }}",
			},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")

	alerts := []*alert.Alert{
		alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "HighLatency",
				"severity":  "critical",
			},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Time{}, false),
		alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "HighLatency",
				"severity":  "critical",
			},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Time{}, false),
	}

	verdict := notifier.Notify(ctx, alerts...)
	require.NoError(t, verdict.Err())
	require.False(t, verdict.ShouldRetry())

	require.Equal(t, "critical", receivedMsg.Metadata["severity"])
	require.Equal(t, "HighLatency", receivedMsg.Metadata["alert_name"])
	require.Equal(t, "2", receivedMsg.Metadata["alert_count"])
	require.Equal(t, "firing", receivedMsg.Metadata["status"])
}

func TestIncidentIOMetadataTemplateError(t *testing.T) {
	// Invalid template references should return an error with no retry.
	u, err := url.Parse("https://example.com")
	require.NoError(t, err)

	notifier, err := New(
		&IncidentioConfig{
			URL:              &amcommoncfg.URL{URL: u},
			HTTPConfig:       &commoncfg.HTTPClientConfig{},
			AlertSourceToken: "test-token",
			Metadata: map[string]string{
				"bad": "{{ .NonExistentMethod }}",
			},
		},
		test.CreateTmpl(t),
		promslog.NewNopLogger(),
	)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = notify.WithGroupKey(ctx, "1")

	alrt := alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "TestAlert"},
		StartsAt: time.Now(),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Time{}, false)

	verdict := notifier.Notify(ctx, alrt)
	require.Error(t, verdict.Err())
	require.Contains(t, verdict.Err().Error(), "failed to render metadata templates")
	require.False(t, verdict.ShouldRetry(), "should not retry on template rendering errors")
}
