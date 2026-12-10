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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	netUrl "net/url"
	"os"
	"strconv"
	"strings"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/template"
)

const (
	// https://discord.com/developers/docs/resources/channel#embed-object-embed-limits - 256 characters or runes.
	maxTitleLenRunes = 256
	// https://discord.com/developers/docs/resources/channel#embed-object-embed-limits - 4096 characters or runes.
	maxDescriptionLenRunes = 4096

	maxContentLenRunes = 2000
)

const (
	colorRed   = 0x992D22
	colorGreen = 0x2ECC71
	colorGrey  = 0x95A5A6
)

var namedColors = map[string]int{
	"red":    colorRed,
	"green":  colorGreen,
	"grey":   colorGrey,
	"yellow": 0xF1C40F,
	"orange": 0xE67E22,
	"blue":   0x3498DB,
	"purple": 0x9B59B6,
}

// Notifier implements a Notifier for Discord notifications.
type Notifier struct {
	conf       *DiscordConfig
	tmpl       *template.Template
	logger     *slog.Logger
	client     *http.Client
	retrier    *notify.Retrier
	webhookURL *amcommoncfg.SecretURL
}

// New returns a new Discord notifier.
func New(c *DiscordConfig, t *template.Template, l *slog.Logger, httpOpts ...commoncfg.HTTPClientOption) (*Notifier, error) {
	client, err := notify.NewClientWithTracing(*c.HTTPConfig, "discord", httpOpts...)
	if err != nil {
		return nil, err
	}
	n := &Notifier{
		conf:       c,
		tmpl:       t,
		logger:     l,
		client:     client,
		retrier:    &notify.Retrier{RetryCodes: []int{http.StatusTooManyRequests}},
		webhookURL: c.WebhookURL,
	}
	return n, nil
}

type webhook struct {
	Content   string         `json:"content"`
	Embeds    []webhookEmbed `json:"embeds"`
	Username  string         `json:"username,omitempty"`
	AvatarURL string         `json:"avatar_url,omitempty"`
}

type webhookEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Color       int    `json:"color"`
}

func parseColor(color string) (int, bool) {
	if namedColor, ok := namedColors[color]; ok {
		return namedColor, true
	}
	hex, isHex := strings.CutPrefix(color, "#")
	if !isHex || len(hex) != 6 {
		return 0, false
	}
	value, err := strconv.ParseUint(hex, 16, 32)
	return int(value), err == nil
}

// Notify implements the Notifier interface.
func (n *Notifier) Notify(ctx context.Context, as ...*alert.Alert) notify.NotifyVerdict {
	key, err := notify.ExtractGroupKey(ctx)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}

	logger := n.logger.With("group_key", key)
	logger.Debug("extracted group key")

	alerts := alert.Alerts(as...)
	data := notify.GetTemplateData(ctx, n.tmpl, as, logger)
	tmpl := notify.TmplText(n.tmpl, data, &err)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}

	title, truncated := notify.TruncateInRunes(tmpl(n.conf.Title), maxTitleLenRunes)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	if truncated {
		logger.Warn("Truncated title", "max_runes", maxTitleLenRunes)
	}
	description, truncated := notify.TruncateInRunes(tmpl(n.conf.Message), maxDescriptionLenRunes)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	if truncated {
		logger.Warn("Truncated message", "max_runes", maxDescriptionLenRunes)
	}

	content, truncated := notify.TruncateInRunes(tmpl(n.conf.Content), maxContentLenRunes)
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	if truncated {
		logger.Warn("Truncated message", "max_runes", maxContentLenRunes)
	}

	color := colorGrey
	if alerts.Status() == model.AlertFiring {
		color = colorRed
	}
	if alerts.Status() == model.AlertResolved {
		color = colorGreen
	}
	renderedColor := strings.TrimSpace(tmpl(n.conf.Color))
	if err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}
	if parsedColor, ok := parseColor(renderedColor); ok {
		color = parsedColor
	} else if renderedColor != "" {
		logger.Warn("Invalid color, using default", "color", renderedColor)
	}

	var url string
	if n.conf.WebhookURL != nil {
		url = n.conf.WebhookURL.String()
	} else {
		b, err := os.ReadFile(n.conf.WebhookURLFile)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("read webhook_url_file: %w", err), notify.DefaultReason)
		}
		url = strings.TrimSpace(string(b))
	}

	w := webhook{
		Content:  content,
		Username: n.conf.Username,
		Embeds: []webhookEmbed{{
			Title:       title,
			Description: description,
			Color:       color,
		}},
	}

	if len(n.conf.AvatarURL) != 0 {
		if _, err := netUrl.Parse(n.conf.AvatarURL); err == nil {
			w.AvatarURL = n.conf.AvatarURL
		} else {
			logger.Warn("Bad avatar url", "key", key)
		}
	}

	var payload bytes.Buffer
	if err = json.NewEncoder(&payload).Encode(w); err != nil {
		return notify.Unrecoverable(err, notify.DefaultReason)
	}

	resp, err := notify.PostJSON(ctx, n.client, url, &payload)
	if err != nil {
		return notify.Retry(0, notify.RedactURL(err), notify.DefaultReason)
	}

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
