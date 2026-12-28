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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	commoncfg "github.com/prometheus/common/config"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/template"
)

// Notifier implements a Notifier for Apprise notifications.
type Notifier struct {
	conf    *AppriseConfig
	tmpl    *template.Template
	logger  *slog.Logger
	client  *http.Client
	retrier *notify.Retrier
}

// New returns a new Apprise notifier.
func New(c *AppriseConfig, t *template.Template, l *slog.Logger, httpOpts ...commoncfg.HTTPClientOption) (*Notifier, error) {
	client, err := notify.NewClientWithTracing(*c.HTTPConfig, "apprise", httpOpts...)
	if err != nil {
		return nil, err
	}
	return &Notifier{
		conf:   c,
		tmpl:   t,
		logger: l,
		client: client,
		// A 424 means at least one service was not notified. It is a failure, but
		// is not retried right away because other services may have been notified.
		// The alerts are sent again at the next group_interval.
		retrier: &notify.Retrier{
			RetryCodes:        []int{http.StatusTooManyRequests},
			CustomDetailsFunc: errDetails,
		},
	}, nil
}

// Message defines the JSON object sent to the Apprise Server.
type Message struct {
	Title  string `json:"title,omitempty"`
	Body   string `json:"body"`
	Type   string `json:"type,omitempty"`
	Format string `json:"format"`
	Tag    string `json:"tag,omitempty"`
}

// Notify implements the Notifier interface.
func (n *Notifier) Notify(ctx context.Context, as ...*alert.Alert) notify.NotifyVerdict {
	key, err := notify.ExtractGroupKey(ctx)
	if err != nil {
		return notify.Unrecoverable(err, notify.MissingContextReason)
	}
	logger := n.logger.With("group_key", key)
	logger.Debug("extracted group key")

	configID, reason, err := n.getConfigID()
	if err != nil {
		return notify.Unrecoverable(err, reason)
	}

	var tmplErr error
	data := notify.GetTemplateData(ctx, n.tmpl, as, logger)
	tmpl := notify.TmplText(n.tmpl, data, &tmplErr)
	tmplBody := tmpl
	if n.conf.Format == "html" {
		tmplBody = notify.TmplHTML(n.tmpl, data, &tmplErr)
	}

	msg := &Message{
		Title:  strings.TrimSpace(tmpl(n.conf.Title)),
		Body:   strings.TrimSpace(tmplBody(n.conf.Message)),
		Type:   strings.TrimSpace(tmpl(n.conf.Type)),
		Format: n.conf.Format,
		Tag:    strings.TrimSpace(tmpl(n.conf.Tags)),
	}
	if tmplErr != nil {
		return notify.Unrecoverable(fmt.Errorf("failed to render templates: %w", tmplErr), notify.TemplateErrorReason)
	}
	if n.conf.Tags != "" && msg.Tag == "" {
		// Without a tag, Apprise would notify the untagged services instead.
		return notify.Unrecoverable(errors.New("tags is empty after templating"), notify.ConfigErrorReason)
	}
	if msg.Body == "" {
		// Apprise rejects empty messages.
		msg.Body = "(no details)"
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(msg); err != nil {
		return notify.Unrecoverable(err, notify.EncodingErrorReason)
	}

	u := n.conf.URL.JoinPath("notify", url.PathEscape(configID))
	resp, err := notify.PostJSON(ctx, n.client, u.String(), &buf)
	if err != nil {
		return notify.Retry(0, notify.RedactURL(err), notify.RequestErrorReason)
	}
	defer notify.Drain(resp)

	shouldRetry, err := n.retrier.Check(resp.StatusCode, resp.Body)
	if err != nil {
		reason := notify.GetFailureReasonFromStatusCode(resp.StatusCode)
		if shouldRetry {
			return notify.Retry(0, err, reason)
		}
		return notify.Unrecoverable(err, reason)
	}
	return notify.Success()
}

// getConfigID returns the configuration ID, read from a file if one is set.
func (n *Notifier) getConfigID() (string, notify.Reason, error) {
	configID := string(n.conf.ConfigID)
	if configID == "" {
		content, err := os.ReadFile(n.conf.ConfigIDFile)
		if err != nil {
			return "", notify.FileReadErrorReason, fmt.Errorf("read config_id_file: %w", err)
		}
		configID = string(content)
	}
	if !validConfigID(configID) {
		return "", notify.ConfigErrorReason, errors.New("config_id is empty or invalid")
	}
	return strings.TrimSpace(configID), notify.DefaultReason, nil
}

// errDetails returns the error sent back by the server. Anything other than
// JSON is left out because error pages can contain the configuration ID.
func errDetails(_ int, body io.Reader) string {
	if body == nil {
		return ""
	}
	content, err := io.ReadAll(body)
	if err != nil || !json.Valid(content) {
		return ""
	}
	return string(content)
}
