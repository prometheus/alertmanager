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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	commoncfg "github.com/prometheus/common/config"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/template"
)

const simpleSMSPath = "/ws/v1/sms/simple"

type simpleSMSRequest struct {
	LineNumber   string   `json:"line_number"`
	Text         string   `json:"text"`
	Recipients   []string `json:"recipients"`
	NumberFormat string   `json:"number_format"`
}

type apiResponse struct {
	Meta struct {
		Status  *bool  `json:"status"`
		Message string `json:"message"`
	} `json:"meta"`
}

// Notifier implements a Notifier for Faraz SMS notifications.
type Notifier struct {
	conf    *FarazSMSConfig
	tmpl    *template.Template
	logger  *slog.Logger
	client  *http.Client
	retrier *notify.Retrier
}

// New returns a new Faraz SMS notifier.
func New(c *FarazSMSConfig, t *template.Template, l *slog.Logger, httpOpts ...commoncfg.HTTPClientOption) (*Notifier, error) {
	client, err := notify.NewClientWithTracing(*c.HTTPConfig, "farazsms", httpOpts...)
	if err != nil {
		return nil, err
	}
	return &Notifier{
		conf:    c,
		tmpl:    t,
		logger:  l,
		client:  client,
		retrier: &notify.Retrier{},
	}, nil
}

// Notify implements the Notifier interface.
func (n *Notifier) Notify(ctx context.Context, as ...*alert.Alert) notify.NotifyVerdict {
	key, ok := notify.GroupKey(ctx)
	if !ok {
		return notify.Unrecoverable(fmt.Errorf("group key missing"), notify.DefaultReason)
	}
	logger := n.logger.With("group_key", key)
	logger.Debug("extracted group key")

	data := notify.GetTemplateData(ctx, n.tmpl, as, logger)

	var err error
	tmpl := notify.TmplText(n.tmpl, data, &err)

	var apiKey string
	if n.conf.APIKey != "" {
		apiKey = string(n.conf.APIKey)
	} else {
		content, readErr := os.ReadFile(n.conf.APIKeyFile)
		if readErr != nil {
			return notify.Unrecoverable(fmt.Errorf("read api_key_file: %w", readErr), notify.DefaultReason)
		}
		apiKey = strings.TrimSpace(string(content))
	}

	lineNumber := strings.TrimSpace(tmpl(n.conf.LineNumber))
	text := strings.TrimSpace(tmpl(n.conf.Message))
	recipients := make([]string, 0, len(n.conf.Recipients))
	for _, r := range n.conf.Recipients {
		if rendered := strings.TrimSpace(tmpl(r)); rendered != "" {
			recipients = append(recipients, rendered)
		}
	}
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	if text == "" {
		text = "(no details)"
	}

	numberFormat := n.conf.NumberFormat
	if numberFormat == "" {
		numberFormat = "english"
	}

	payload := simpleSMSRequest{
		LineNumber:   lineNumber,
		Text:         text,
		Recipients:   recipients,
		NumberFormat: numberFormat,
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}

	baseURL := defaultAPIURL
	if n.conf.APIURL != nil {
		baseURL = strings.TrimRight(n.conf.APIURL.String(), "/")
	}
	endpoint := baseURL + simpleSMSPath

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Api-Key", apiKey)

	logger.Debug("Sending Faraz SMS notification", "incident", key, "recipients", len(recipients))
	resp, err := n.client.Do(req)
	if err != nil {
		return notify.Retry(0, notify.RedactURL(err), notify.DefaultReason)
	}
	defer notify.Drain(resp)

	bodyBytes, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return notify.Retry(0, readErr, notify.DefaultReason)
	}

	shouldRetry, err := n.retrier.Check(resp.StatusCode, bytes.NewReader(bodyBytes))
	if err != nil {
		reason := notify.GetFailureReasonFromStatusCode(resp.StatusCode)
		if shouldRetry {
			return notify.Retry(0, err, reason)
		}
		return notify.Unrecoverable(err, reason)
	}

	if len(bodyBytes) > 0 {
		var parsed apiResponse
		if json.Unmarshal(bodyBytes, &parsed) == nil && parsed.Meta.Status != nil && !*parsed.Meta.Status {
			msg := parsed.Meta.Message
			if msg == "" {
				msg = "Faraz SMS API returned status false"
			}
			return notify.Unrecoverable(fmt.Errorf("farazsms: %s", msg), notify.DefaultReason)
		}
	}

	return notify.Success()
}
