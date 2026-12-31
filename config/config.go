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

package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v2"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/matcher/compat"
	"github.com/prometheus/alertmanager/notify/discord"
	"github.com/prometheus/alertmanager/notify/email"
	"github.com/prometheus/alertmanager/notify/incidentio"
	"github.com/prometheus/alertmanager/notify/jira"
	"github.com/prometheus/alertmanager/notify/mattermost"
	"github.com/prometheus/alertmanager/notify/msteams"
	"github.com/prometheus/alertmanager/notify/msteamsv2"
	"github.com/prometheus/alertmanager/notify/opsgenie"
	"github.com/prometheus/alertmanager/notify/pagerduty"
	"github.com/prometheus/alertmanager/notify/pushover"
	"github.com/prometheus/alertmanager/notify/rocketchat"
	"github.com/prometheus/alertmanager/notify/slack"
	"github.com/prometheus/alertmanager/notify/sns"
	"github.com/prometheus/alertmanager/notify/telegram"
	"github.com/prometheus/alertmanager/notify/victorops"
	"github.com/prometheus/alertmanager/notify/webex"
	"github.com/prometheus/alertmanager/notify/webhook"
	"github.com/prometheus/alertmanager/notify/wechat"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/timeinterval"
	"github.com/prometheus/alertmanager/tracing"
)

// Load parses the YAML input s into a Config.
func Load(s string) (*Config, error) {
	cfg := &Config{}
	err := yaml.UnmarshalStrict([]byte(s), cfg)
	if err != nil {
		return nil, err
	}
	// Check if we have a root route. We cannot check for it in the
	// UnmarshalYAML method because it won't be called if the input is empty
	// (e.g. the config file is empty or only contains whitespace).
	if cfg.Route == nil {
		return nil, errors.New("no route provided in config")
	}

	// Check if continue in root route.
	if cfg.Route.Continue {
		return nil, errors.New("cannot have continue in root route")
	}

	cfg.original = s
	return cfg, nil
}

// LoadFile parses the given YAML file into a Config.
func LoadFile(filename string) (*Config, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	cfg, err := Load(string(content))
	if err != nil {
		return nil, err
	}

	resolveFilepaths(filepath.Dir(filename), cfg)
	return cfg, nil
}

// resolveFilepaths joins all relative paths in a configuration
// with a given base directory.
func resolveFilepaths(baseDir string, cfg *Config) {
	join := func(fp string) string {
		if len(fp) > 0 && !filepath.IsAbs(fp) {
			fp = filepath.Join(baseDir, fp)
		}
		return fp
	}

	for i, tf := range cfg.Templates {
		cfg.Templates[i] = join(tf)
	}

	cfg.Global.HTTPConfig.SetDirectory(baseDir)
	for _, receiver := range cfg.Receivers {
		for _, cfg := range receiver.OpsGenieConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.PagerdutyConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.PushoverConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.SlackConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.VictorOpsConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.WebhookConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.WechatConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.SNSConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.TelegramConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.DiscordConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.WebexConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.MSTeamsConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.MSTeamsV2Configs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.JiraConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.RocketchatConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
		for _, cfg := range receiver.MattermostConfigs {
			cfg.HTTPConfig.SetDirectory(baseDir)
		}
	}

	for i := range cfg.EventRecorder.FileOutputs {
		cfg.EventRecorder.FileOutputs[i].Path = join(cfg.EventRecorder.FileOutputs[i].Path)
	}
	for _, out := range cfg.EventRecorder.WebhookOutputs {
		if out.HTTPConfig != nil {
			out.HTTPConfig.SetDirectory(baseDir)
		}
	}
	for _, out := range cfg.EventRecorder.KafkaOutputs {
		if out.TLSConfig != nil {
			out.TLSConfig.SetDirectory(baseDir)
		}
	}
}

// MuteTimeInterval represents a named set of time intervals for which a route should be muted.
type MuteTimeInterval struct {
	Name          string                      `yaml:"name" json:"name"`
	TimeIntervals []timeinterval.TimeInterval `yaml:"time_intervals" json:"time_intervals"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for MuteTimeInterval.
func (mt *MuteTimeInterval) UnmarshalYAML(unmarshal func(any) error) error {
	type plain MuteTimeInterval
	if err := unmarshal((*plain)(mt)); err != nil {
		return err
	}
	if mt.Name == "" {
		return errors.New("missing name in mute time interval")
	}
	return nil
}

// TimeInterval represents a named set of time intervals for which a route should be muted.
type TimeInterval struct {
	Name          string                      `yaml:"name" json:"name"`
	TimeIntervals []timeinterval.TimeInterval `yaml:"time_intervals" json:"time_intervals"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for MuteTimeInterval.
func (ti *TimeInterval) UnmarshalYAML(unmarshal func(any) error) error {
	type plain TimeInterval
	if err := unmarshal((*plain)(ti)); err != nil {
		return err
	}
	if ti.Name == "" {
		return errors.New("missing name in time interval")
	}
	return nil
}

// Config is the top-level configuration for Alertmanager's config files.
type Config struct {
	Global       *GlobalConfig             `yaml:"global,omitempty" json:"global,omitempty"`
	Route        *Route                    `yaml:"route,omitempty" json:"route,omitempty"`
	Aggregations []Aggregation             `yaml:"aggregations,omitempty" json:"aggregations,omitempty"`
	InhibitRules []amcommoncfg.InhibitRule `yaml:"inhibit_rules,omitempty" json:"inhibit_rules,omitempty"`
	Receivers    []Receiver                `yaml:"receivers,omitempty" json:"receivers,omitempty"`
	Templates    []string                  `yaml:"templates" json:"templates"`
	// Deprecated. Remove before v1.0 release.
	MuteTimeIntervals []MuteTimeInterval `yaml:"mute_time_intervals,omitempty" json:"mute_time_intervals,omitempty"`
	TimeIntervals     []TimeInterval     `yaml:"time_intervals,omitempty" json:"time_intervals,omitempty"`

	TracingConfig tracing.TracingConfig `yaml:"tracing,omitempty" json:"tracing,omitempty"`

	EventRecorder eventrecorder.Config `yaml:"event_recorder,omitempty" json:"event_recorder,omitempty"`

	// original is the input from which the config was parsed.
	original string
}

func (c Config) String() string {
	b, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Sprintf("<error creating config string: %s>", err)
	}
	return string(b)
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for Config.
func (c *Config) UnmarshalYAML(unmarshal func(any) error) error {
	// We want to set c to the defaults and then overwrite it with the input.
	// To make unmarshal fill the plain data struct rather than calling UnmarshalYAML
	// again, we have to hide it using a type indirection.
	type plain Config
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}

	// If a global block was open but empty the default global config is overwritten.
	// We have to restore it here.
	if c.Global == nil {
		c.Global = &GlobalConfig{}
		*c.Global = DefaultGlobalConfig()
	}

	if c.Global.SlackAppToken != "" && len(c.Global.SlackAppTokenFile) > 0 {
		return errors.New("at most one of slack_app_token & slack_app_token_file must be configured")
	}

	if c.Global.SlackAPIURL != nil && len(c.Global.SlackAPIURLFile) > 0 {
		return errors.New("at most one of slack_api_url & slack_api_url_file must be configured")
	}

	if (c.Global.SlackAppToken != "" || len(c.Global.SlackAppTokenFile) > 0) && (c.Global.SlackAPIURL != nil || len(c.Global.SlackAPIURLFile) > 0) {
		// Support transition from workaround suggested in https://github.com/prometheus/alertmanager/issues/2513,
		// where users might set `slack_api_url` at the top level and then have `http_config` with individual
		// bearer tokens in the receivers.
		if c.Global.SlackAPIURL.String() != c.Global.SlackAppURL.String() {
			return errors.New("at most one of slack_app_token/slack_app_token_file & slack_api_url/slack_api_url_file must be configured")
		}
	}

	if c.Global.OpsGenieAPIKey != "" && len(c.Global.OpsGenieAPIKeyFile) > 0 {
		return errors.New("at most one of opsgenie_api_key & opsgenie_api_key_file must be configured")
	}

	if c.Global.VictorOpsAPIKey != "" && len(c.Global.VictorOpsAPIKeyFile) > 0 {
		return errors.New("at most one of victorops_api_key & victorops_api_key_file must be configured")
	}

	if c.Global.TelegramBotToken != "" && len(c.Global.TelegramBotTokenFile) > 0 {
		return errors.New("at most one of telegram_bot_token & telegram_bot_token_file must be configured")
	}

	if len(c.Global.SMTPAuthPassword) > 0 && len(c.Global.SMTPAuthPasswordFile) > 0 {
		return errors.New("at most one of smtp_auth_password & smtp_auth_password_file must be configured")
	}

	if c.Global.RocketchatToken != nil && len(c.Global.RocketchatTokenFile) > 0 {
		return errors.New("at most one of rocketchat_token & rocketchat_token_file must be configured")
	}

	if c.Global.RocketchatTokenID != nil && len(c.Global.RocketchatTokenIDFile) > 0 {
		return errors.New("at most one of rocketchat_token_id & rocketchat_token_id_file must be configured")
	}

	if len(c.Global.SMTPAuthSecret) > 0 && len(c.Global.SMTPAuthSecretFile) > 0 {
		return fmt.Errorf("at most one of smtp_auth_secret & smtp_auth_secret_file must be configured")
	}

	if c.Global.WeChatAPISecret != "" && len(c.Global.WeChatAPISecretFile) > 0 {
		return errors.New("at most one of wechat_api_secret & wechat_api_secret_file must be configured")
	}

	if c.Global.MattermostWebhookURL != nil && len(c.Global.MattermostWebhookURLFile) > 0 {
		return errors.New("at most one of mattermost_webhook_url & mattermost_webhook_url_file must be configured")
	}

	names := map[string]struct{}{}

	for _, rcv := range c.Receivers {
		if _, ok := names[rcv.Name]; ok {
			return fmt.Errorf("notification config name %q is not unique", rcv.Name)
		}
		for _, wh := range rcv.WebhookConfigs {
			if wh == nil {
				return errors.New("missing webhook config")
			}
			wh.HTTPConfig = cmp.Or(wh.HTTPConfig, c.Global.HTTPConfig)
		}
		for _, ec := range rcv.EmailConfigs {
			if ec == nil {
				return errors.New("missing email config")
			}
			ec.TLSConfig = cmp.Or(ec.TLSConfig, c.Global.SMTPTLSConfig)
			ec.Smarthost = cmp.Or(ec.Smarthost, c.Global.SMTPSmarthost)
			if ec.Smarthost.String() == "" {
				return errors.New("no global SMTP smarthost set")
			}
			ec.From = cmp.Or(ec.From, c.Global.SMTPFrom)
			if ec.From == "" {
				return errors.New("no global SMTP from set")
			}
			ec.Hello = cmp.Or(ec.Hello, c.Global.SMTPHello)
			ec.AuthUsername = cmp.Or(ec.AuthUsername, c.Global.SMTPAuthUsername)
			if ec.AuthPassword == "" && ec.AuthPasswordFile == "" {
				ec.AuthPassword = c.Global.SMTPAuthPassword
				ec.AuthPasswordFile = c.Global.SMTPAuthPasswordFile
			}
			if ec.AuthSecret == "" && ec.AuthSecretFile == "" {
				ec.AuthSecret = c.Global.SMTPAuthSecret
				ec.AuthSecretFile = c.Global.SMTPAuthSecretFile
			}
			ec.AuthIdentity = cmp.Or(ec.AuthIdentity, c.Global.SMTPAuthIdentity)
			if ec.RequireTLS == nil {
				ec.RequireTLS = new(bool)
				*ec.RequireTLS = c.Global.SMTPRequireTLS
			}
			if ec.ForceImplicitTLS == nil {
				ec.ForceImplicitTLS = c.Global.SMTPForceImplicitTLS
			}
		}
		for _, sc := range rcv.SlackConfigs {
			if sc == nil {
				sc = &slack.SlackConfig{}
			}
			sc.AppURL = cmp.Or(sc.AppURL, c.Global.SlackAppURL)
			if sc.AppURL == nil {
				return errors.New("no global Slack App URL set")
			}
			// we only want to set the app token from global if there's no local authorization or webhook url
			if sc.AppToken == "" && len(sc.AppTokenFile) == 0 && (sc.HTTPConfig == nil || sc.HTTPConfig.Authorization == nil) && sc.APIURL == nil && len(sc.APIURLFile) == 0 {
				sc.AppToken = c.Global.SlackAppToken
				sc.AppTokenFile = c.Global.SlackAppTokenFile
			}
			if sc.APIURL == nil && len(sc.APIURLFile) == 0 {
				sc.APIURL = c.Global.SlackAPIURL
				sc.APIURLFile = c.Global.SlackAPIURLFile
			}
			if sc.APIURL == nil && len(sc.APIURLFile) == 0 && sc.AppToken == "" && len(sc.AppTokenFile) == 0 {
				return errors.New("no Slack API URL nor App token set either inline or in a file")
			}
			if sc.HTTPConfig == nil {
				// we don't want to change the global http config when setting the receiver's http config, do we do a copy
				httpconfig := *c.Global.HTTPConfig
				sc.HTTPConfig = &httpconfig
			}
			if sc.AppToken != "" || len(sc.AppTokenFile) != 0 {
				if sc.HTTPConfig.Authorization != nil {
					return errors.New("http authorization can't be set when using Slack App tokens")
				}
				sc.HTTPConfig.Authorization = &commoncfg.Authorization{
					Type:            "Bearer",
					Credentials:     commoncfg.Secret(sc.AppToken),
					CredentialsFile: sc.AppTokenFile,
				}
				sc.APIURL = (*amcommoncfg.SecretURL)(sc.AppURL)
			}
			if err := slack.ValidateUpdateMessageAPIURL(sc.UpdateMessage, sc.APIURL, sc.APIURLFile); err != nil {
				return err
			}
			if err := slack.ValidatePostUpdatesToThreadAPIURL(sc.PostUpdatesToThread, sc.APIURL, sc.APIURLFile); err != nil {
				return err
			}
		}
		for _, poc := range rcv.PushoverConfigs {
			if poc == nil {
				return errors.New("missing pushover config")
			}
			poc.HTTPConfig = cmp.Or(poc.HTTPConfig, c.Global.HTTPConfig)
		}
		for _, pdc := range rcv.PagerdutyConfigs {
			if pdc == nil {
				return errors.New("missing pagerduty config")
			}
			pdc.HTTPConfig = cmp.Or(pdc.HTTPConfig, c.Global.HTTPConfig)
			pdc.URL = cmp.Or(pdc.URL, c.Global.PagerdutyURL)
			if pdc.URL == nil {
				return errors.New("no global PagerDuty URL set")
			}
		}
		for _, iio := range rcv.IncidentioConfigs {
			if iio == nil {
				return errors.New("missing incidentio config")
			}
			iio.HTTPConfig = cmp.Or(iio.HTTPConfig, c.Global.HTTPConfig)
		}
		for _, ogc := range rcv.OpsGenieConfigs {
			if ogc == nil {
				ogc = &opsgenie.OpsGenieConfig{}
			}
			ogc.HTTPConfig = cmp.Or(ogc.HTTPConfig, c.Global.HTTPConfig)
			ogc.APIURL = cmp.Or(ogc.APIURL, c.Global.OpsGenieAPIURL)
			if ogc.APIURL == nil {
				return errors.New("no global OpsGenie URL set")
			}
			if !strings.HasSuffix(ogc.APIURL.Path, "/") {
				ogc.APIURL.Path += "/"
			}
			if ogc.APIKey == "" && len(ogc.APIKeyFile) == 0 {
				if c.Global.OpsGenieAPIKey == "" && len(c.Global.OpsGenieAPIKeyFile) == 0 {
					return errors.New("no global OpsGenie API Key set either inline or in a file")
				}
				ogc.APIKey = c.Global.OpsGenieAPIKey
				ogc.APIKeyFile = c.Global.OpsGenieAPIKeyFile
			}
		}
		for _, wcc := range rcv.WechatConfigs {
			if wcc == nil {
				wcc = &wechat.WechatConfig{}
			}
			wcc.HTTPConfig = cmp.Or(wcc.HTTPConfig, c.Global.HTTPConfig)
			wcc.APIURL = cmp.Or(wcc.APIURL, c.Global.WeChatAPIURL)
			if wcc.APIURL == nil {
				return errors.New("no global Wechat URL set")
			}

			if wcc.APISecret == "" && len(wcc.APISecretFile) == 0 {
				if c.Global.WeChatAPISecret == "" && len(c.Global.WeChatAPISecretFile) == 0 {
					return errors.New("no global Wechat Api Secret set either inline or in a file")
				}
				wcc.APISecret = c.Global.WeChatAPISecret
				wcc.APISecretFile = c.Global.WeChatAPISecretFile
			}

			wcc.CorpID = cmp.Or(wcc.CorpID, c.Global.WeChatAPICorpID)
			if wcc.CorpID == "" {
				return errors.New("no global Wechat CorpID set")
			}

			if !strings.HasSuffix(wcc.APIURL.Path, "/") {
				wcc.APIURL.Path += "/"
			}
		}
		for _, voc := range rcv.VictorOpsConfigs {
			if voc == nil {
				return errors.New("missing victorops config")
			}
			voc.HTTPConfig = cmp.Or(voc.HTTPConfig, c.Global.HTTPConfig)
			voc.APIURL = cmp.Or(voc.APIURL, c.Global.VictorOpsAPIURL)
			if voc.APIURL == nil {
				return errors.New("no global VictorOps URL set")
			}
			if !strings.HasSuffix(voc.APIURL.Path, "/") {
				voc.APIURL.Path += "/"
			}
			if voc.APIKey == "" && len(voc.APIKeyFile) == 0 {
				if c.Global.VictorOpsAPIKey == "" && len(c.Global.VictorOpsAPIKeyFile) == 0 {
					return errors.New("no global VictorOps API Key set")
				}
				voc.APIKey = c.Global.VictorOpsAPIKey
				voc.APIKeyFile = c.Global.VictorOpsAPIKeyFile
			}
		}
		for _, snsCfg := range rcv.SNSConfigs {
			if snsCfg == nil {
				return errors.New("missing sns config")
			}
			snsCfg.HTTPConfig = cmp.Or(snsCfg.HTTPConfig, c.Global.HTTPConfig)
		}

		for _, telegramCfg := range rcv.TelegramConfigs {
			if telegramCfg == nil {
				return errors.New("missing telegram config")
			}
			telegramCfg.HTTPConfig = cmp.Or(telegramCfg.HTTPConfig, c.Global.HTTPConfig)
			telegramCfg.APIUrl = cmp.Or(telegramCfg.APIUrl, c.Global.TelegramAPIUrl)
			if telegramCfg.BotToken == "" && len(telegramCfg.BotTokenFile) == 0 {
				if c.Global.TelegramBotToken == "" && len(c.Global.TelegramBotTokenFile) == 0 {
					return errors.New("missing bot_token or bot_token_file on telegram_config")
				}
				telegramCfg.BotToken = c.Global.TelegramBotToken
				telegramCfg.BotTokenFile = c.Global.TelegramBotTokenFile
			}
		}
		for _, discordCfg := range rcv.DiscordConfigs {
			if discordCfg == nil {
				return errors.New("missing discord config")
			}
			discordCfg.HTTPConfig = cmp.Or(discordCfg.HTTPConfig, c.Global.HTTPConfig)
			if discordCfg.WebhookURL == nil && len(discordCfg.WebhookURLFile) == 0 {
				return errors.New("no discord webhook URL or URLFile provided")
			}
		}
		for _, webexCfg := range rcv.WebexConfigs {
			if webexCfg == nil {
				return errors.New("missing webex config")
			}
			webexCfg.HTTPConfig = cmp.Or(webexCfg.HTTPConfig, c.Global.HTTPConfig)
			webexCfg.APIURL = cmp.Or(webexCfg.APIURL, c.Global.WebexAPIURL)
			if webexCfg.APIURL == nil {
				return errors.New("no global Webex URL set")
			}
		}
		for _, msteamsCfg := range rcv.MSTeamsConfigs {
			if msteamsCfg == nil {
				return errors.New("missing msteams config")
			}
			msteamsCfg.HTTPConfig = cmp.Or(msteamsCfg.HTTPConfig, c.Global.HTTPConfig)
			if msteamsCfg.WebhookURL == nil && len(msteamsCfg.WebhookURLFile) == 0 {
				return errors.New("no msteams webhook URL or URLFile provided")
			}
		}
		for _, msteamsv2Cfg := range rcv.MSTeamsV2Configs {
			if msteamsv2Cfg == nil {
				return errors.New("missing msteamsv2 config")
			}
			if msteamsv2Cfg.HTTPConfig == nil {
				// copy the global config so receiver-level mutations don't affect it
				httpCfg := *c.Global.HTTPConfig
				msteamsv2Cfg.HTTPConfig = &httpCfg
			} else if msteamsv2Cfg.HTTPConfig.ProxyURL.URL == nil {
				// receiver has a partial http_config but no proxy_url set,
				// so inherit only the proxy_url from global, leaving any
				// other proxy fields the receiver set (NoProxy, etc.) intact
				msteamsv2Cfg.HTTPConfig.ProxyURL = c.Global.HTTPConfig.ProxyURL
			}
			if msteamsv2Cfg.WebhookURL == nil && len(msteamsv2Cfg.WebhookURLFile) == 0 {
				return errors.New("no msteamsv2 webhook URL or URLFile provided")
			}
		}
		for _, jiraCfg := range rcv.JiraConfigs {
			if jiraCfg == nil {
				return errors.New("missing jira config")
			}
			jiraCfg.HTTPConfig = cmp.Or(jiraCfg.HTTPConfig, c.Global.HTTPConfig)
			jiraCfg.APIURL = cmp.Or(jiraCfg.APIURL, c.Global.JiraAPIURL)
			if jiraCfg.APIURL == nil {
				return errors.New("no global Jira Cloud URL set")
			}
		}
		for _, rocketchatcfg := range rcv.RocketchatConfigs {
			if rocketchatcfg == nil {
				rocketchatcfg = &rocketchat.RocketchatConfig{}
			}
			rocketchatcfg.HTTPConfig = cmp.Or(rocketchatcfg.HTTPConfig, c.Global.HTTPConfig)
			rocketchatcfg.APIURL = cmp.Or(rocketchatcfg.APIURL, c.Global.RocketchatAPIURL)
			if rocketchatcfg.TokenID == nil && len(rocketchatcfg.TokenIDFile) == 0 {
				if c.Global.RocketchatTokenID == nil && len(c.Global.RocketchatTokenIDFile) == 0 {
					return errors.New("no global Rocketchat TokenID set either inline or in a file")
				}
				rocketchatcfg.TokenID = c.Global.RocketchatTokenID
				rocketchatcfg.TokenIDFile = c.Global.RocketchatTokenIDFile
			}
			if rocketchatcfg.Token == nil && len(rocketchatcfg.TokenFile) == 0 {
				if c.Global.RocketchatToken == nil && len(c.Global.RocketchatTokenFile) == 0 {
					return errors.New("no global Rocketchat Token set either inline or in a file")
				}
				rocketchatcfg.Token = c.Global.RocketchatToken
				rocketchatcfg.TokenFile = c.Global.RocketchatTokenFile
			}
		}
		for _, mattermostCfg := range rcv.MattermostConfigs {
			if mattermostCfg == nil {
				return errors.New("missing mattermost config")
			}
			mattermostCfg.HTTPConfig = cmp.Or(mattermostCfg.HTTPConfig, c.Global.HTTPConfig)
			if mattermostCfg.WebhookURL == nil && len(mattermostCfg.WebhookURLFile) == 0 {
				if c.Global.MattermostWebhookURL == nil && len(c.Global.MattermostWebhookURLFile) == 0 {
					return errors.New("missing webhook_url or webhook_url_file on mattermost_config")
				}
				mattermostCfg.WebhookURL = c.Global.MattermostWebhookURL
				mattermostCfg.WebhookURLFile = c.Global.MattermostWebhookURLFile
			}
		}

		names[rcv.Name] = struct{}{}
	}

	aggregations := map[string]*Aggregation{}
	for i := range c.Aggregations {
		agg := &c.Aggregations[i]
		if _, ok := aggregations[agg.Name]; ok {
			return fmt.Errorf("aggregation %q is not unique", agg.Name)
		}
		if _, ok := names[agg.Receiver]; !ok {
			return fmt.Errorf("undefined receiver %q used in aggregation %q", agg.Receiver, agg.Name)
		}
		aggregations[agg.Name] = agg
	}

	// The root route must not have any matchers as it is the fallback node
	// for all alerts.
	if c.Route == nil {
		return errors.New("no routes provided")
	}
	_, rootHasAggregation := aggregations[c.Route.Aggregation]
	if len(c.Route.Receiver) == 0 && !rootHasAggregation {
		return errors.New("root route must specify a default receiver")
	}
	if len(c.Route.Match) > 0 || len(c.Route.MatchRE) > 0 || len(c.Route.Matchers) > 0 {
		return errors.New("root route must not have any matchers")
	}
	rootMuteTimeIntervals, rootActiveTimeIntervals := c.Route.MuteTimeIntervals, c.Route.ActiveTimeIntervals
	if agg, ok := aggregations[c.Route.Aggregation]; ok {
		rootMuteTimeIntervals, rootActiveTimeIntervals = agg.MuteTimeIntervals, agg.ActiveTimeIntervals
	}
	if len(rootMuteTimeIntervals) > 0 {
		return errors.New("root route must not have any mute time intervals")
	}

	if len(rootActiveTimeIntervals) > 0 {
		return errors.New("root route must not have any active time intervals")
	}

	// Validate that all receivers used in the routing tree are defined.
	if err := checkReceiver(c.Route, names); err != nil {
		return err
	}

	// Validate aggregations referenced in the routing tree.
	if err := checkAggregation(c.Route, aggregations, map[string]struct{}{}); err != nil {
		return err
	}

	tiNames := make(map[string]struct{})

	// read mute time intervals until deprecated
	for _, mt := range c.MuteTimeIntervals {
		if _, ok := tiNames[mt.Name]; ok {
			return fmt.Errorf("mute time interval %q is not unique", mt.Name)
		}
		tiNames[mt.Name] = struct{}{}
	}

	for _, mt := range c.TimeIntervals {
		if _, ok := tiNames[mt.Name]; ok {
			return fmt.Errorf("time interval %q is not unique", mt.Name)
		}
		tiNames[mt.Name] = struct{}{}
	}

	for _, agg := range c.Aggregations {
		for _, name := range agg.MuteTimeIntervals {
			if _, ok := tiNames[name]; !ok {
				return fmt.Errorf("undefined time interval %q used in aggregation %q", name, agg.Name)
			}
		}
		for _, name := range agg.ActiveTimeIntervals {
			if _, ok := tiNames[name]; !ok {
				return fmt.Errorf("undefined time interval %q used in aggregation %q", name, agg.Name)
			}
		}
	}

	return checkTimeInterval(c.Route, tiNames)
}

// checkAggregation validates the aggregations referenced in the routing tree:
// routes referencing a configured aggregation must not set options inline, and
// an implicit aggregation name (not in aggregations) may only be used on one
// route.
func checkAggregation(r *Route, aggregations map[string]*Aggregation, implicit map[string]struct{}) error {
	for _, sr := range r.Routes {
		if err := checkAggregation(sr, aggregations, implicit); err != nil {
			return err
		}
	}
	if r.Aggregation == "" {
		return nil
	}
	if _, ok := aggregations[r.Aggregation]; ok {
		if option := r.inlineOption(); option != "" {
			return fmt.Errorf("route with aggregation %q must not set %s", r.Aggregation, option)
		}
		return nil
	}
	if _, ok := implicit[r.Aggregation]; ok {
		return fmt.Errorf("undefined aggregation %q used in multiple routes", r.Aggregation)
	}
	implicit[r.Aggregation] = struct{}{}
	return nil
}

// checkReceiver returns an error if a node in the routing tree
// references a receiver not in the given map.
func checkReceiver(r *Route, receivers map[string]struct{}) error {
	for _, sr := range r.Routes {
		if err := checkReceiver(sr, receivers); err != nil {
			return err
		}
	}
	if r.Receiver == "" {
		return nil
	}
	if _, ok := receivers[r.Receiver]; !ok {
		return fmt.Errorf("undefined receiver %q used in route", r.Receiver)
	}
	return nil
}

func checkTimeInterval(r *Route, timeIntervals map[string]struct{}) error {
	for _, sr := range r.Routes {
		if err := checkTimeInterval(sr, timeIntervals); err != nil {
			return err
		}
	}

	for _, ti := range r.ActiveTimeIntervals {
		if _, ok := timeIntervals[ti]; !ok {
			return fmt.Errorf("undefined time interval %q used in route", ti)
		}
	}

	for _, tm := range r.MuteTimeIntervals {
		if _, ok := timeIntervals[tm]; !ok {
			return fmt.Errorf("undefined time interval %q used in route", tm)
		}
	}
	return nil
}

// DefaultGlobalConfig returns GlobalConfig with default values.
func DefaultGlobalConfig() GlobalConfig {
	defaultHTTPConfig := commoncfg.DefaultHTTPClientConfig
	defaultSMTPTLSConfig := commoncfg.TLSConfig{}

	return GlobalConfig{
		ResolveTimeout:   model.Duration(5 * time.Minute),
		HTTPConfig:       &defaultHTTPConfig,
		SMTPHello:        "localhost",
		SMTPRequireTLS:   true,
		SMTPTLSConfig:    &defaultSMTPTLSConfig,
		PagerdutyURL:     amcommoncfg.MustParseURL("https://events.pagerduty.com/v2/enqueue"),
		OpsGenieAPIURL:   amcommoncfg.MustParseURL("https://api.opsgenie.com/"),
		WeChatAPIURL:     amcommoncfg.MustParseURL("https://qyapi.weixin.qq.com/cgi-bin/"),
		VictorOpsAPIURL:  amcommoncfg.MustParseURL("https://alert.victorops.com/integrations/generic/20131114/alert/"),
		TelegramAPIUrl:   amcommoncfg.MustParseURL("https://api.telegram.org"),
		WebexAPIURL:      amcommoncfg.MustParseURL("https://webexapis.com/v1/messages"),
		RocketchatAPIURL: amcommoncfg.MustParseURL("https://open.rocket.chat/"),
		SlackAppURL:      amcommoncfg.MustParseURL(slack.PostMessageURL),
	}
}

// GlobalConfig defines configuration parameters that are valid globally
// unless overwritten.
type GlobalConfig struct {
	// ResolveTimeout is the time after which an alert is declared resolved
	// if it has not been updated.
	ResolveTimeout model.Duration `yaml:"resolve_timeout" json:"resolve_timeout"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`

	JiraAPIURL               *amcommoncfg.URL       `yaml:"jira_api_url,omitempty" json:"jira_api_url,omitempty"`
	SMTPFrom                 string                 `yaml:"smtp_from,omitempty" json:"smtp_from,omitempty"`
	SMTPHello                string                 `yaml:"smtp_hello,omitempty" json:"smtp_hello,omitempty"`
	SMTPSmarthost            amcommoncfg.HostPort   `yaml:"smtp_smarthost,omitempty" json:"smtp_smarthost,omitempty"`
	SMTPAuthUsername         string                 `yaml:"smtp_auth_username,omitempty" json:"smtp_auth_username,omitempty"`
	SMTPAuthPassword         commoncfg.Secret       `yaml:"smtp_auth_password,omitempty" json:"smtp_auth_password,omitempty"`
	SMTPAuthPasswordFile     string                 `yaml:"smtp_auth_password_file,omitempty" json:"smtp_auth_password_file,omitempty"`
	SMTPAuthSecret           commoncfg.Secret       `yaml:"smtp_auth_secret,omitempty" json:"smtp_auth_secret,omitempty"`
	SMTPAuthSecretFile       string                 `yaml:"smtp_auth_secret_file,omitempty" json:"smtp_auth_secret_file,omitempty"`
	SMTPAuthIdentity         string                 `yaml:"smtp_auth_identity,omitempty" json:"smtp_auth_identity,omitempty"`
	SMTPRequireTLS           bool                   `yaml:"smtp_require_tls" json:"smtp_require_tls,omitempty"`
	SMTPTLSConfig            *commoncfg.TLSConfig   `yaml:"smtp_tls_config,omitempty" json:"smtp_tls_config,omitempty"`
	SMTPForceImplicitTLS     *bool                  `yaml:"smtp_force_implicit_tls,omitempty" json:"smtp_force_implicit_tls,omitempty"`
	SlackAPIURL              *amcommoncfg.SecretURL `yaml:"slack_api_url,omitempty" json:"slack_api_url,omitempty"`
	SlackAPIURLFile          string                 `yaml:"slack_api_url_file,omitempty" json:"slack_api_url_file,omitempty"`
	SlackAppToken            commoncfg.Secret       `yaml:"slack_app_token,omitempty" json:"slack_app_token,omitempty"`
	SlackAppTokenFile        string                 `yaml:"slack_app_token_file,omitempty" json:"slack_app_token_file,omitempty"`
	SlackAppURL              *amcommoncfg.URL       `yaml:"slack_app_url,omitempty" json:"slack_app_url,omitempty"`
	PagerdutyURL             *amcommoncfg.URL       `yaml:"pagerduty_url,omitempty" json:"pagerduty_url,omitempty"`
	OpsGenieAPIURL           *amcommoncfg.URL       `yaml:"opsgenie_api_url,omitempty" json:"opsgenie_api_url,omitempty"`
	OpsGenieAPIKey           commoncfg.Secret       `yaml:"opsgenie_api_key,omitempty" json:"opsgenie_api_key,omitempty"`
	OpsGenieAPIKeyFile       string                 `yaml:"opsgenie_api_key_file,omitempty" json:"opsgenie_api_key_file,omitempty"`
	WeChatAPIURL             *amcommoncfg.URL       `yaml:"wechat_api_url,omitempty" json:"wechat_api_url,omitempty"`
	WeChatAPISecret          commoncfg.Secret       `yaml:"wechat_api_secret,omitempty" json:"wechat_api_secret,omitempty"`
	WeChatAPISecretFile      string                 `yaml:"wechat_api_secret_file,omitempty" json:"wechat_api_secret_file,omitempty"`
	WeChatAPICorpID          string                 `yaml:"wechat_api_corp_id,omitempty" json:"wechat_api_corp_id,omitempty"`
	VictorOpsAPIURL          *amcommoncfg.URL       `yaml:"victorops_api_url,omitempty" json:"victorops_api_url,omitempty"`
	VictorOpsAPIKey          commoncfg.Secret       `yaml:"victorops_api_key,omitempty" json:"victorops_api_key,omitempty"`
	VictorOpsAPIKeyFile      string                 `yaml:"victorops_api_key_file,omitempty" json:"victorops_api_key_file,omitempty"`
	TelegramAPIUrl           *amcommoncfg.URL       `yaml:"telegram_api_url,omitempty" json:"telegram_api_url,omitempty"`
	TelegramBotToken         commoncfg.Secret       `yaml:"telegram_bot_token,omitempty" json:"telegram_bot_token,omitempty"`
	TelegramBotTokenFile     string                 `yaml:"telegram_bot_token_file,omitempty" json:"telegram_bot_token_file,omitempty"`
	WebexAPIURL              *amcommoncfg.URL       `yaml:"webex_api_url,omitempty" json:"webex_api_url,omitempty"`
	RocketchatAPIURL         *amcommoncfg.URL       `yaml:"rocketchat_api_url,omitempty" json:"rocketchat_api_url,omitempty"`
	RocketchatToken          *commoncfg.Secret      `yaml:"rocketchat_token,omitempty" json:"rocketchat_token,omitempty"`
	RocketchatTokenFile      string                 `yaml:"rocketchat_token_file,omitempty" json:"rocketchat_token_file,omitempty"`
	RocketchatTokenID        *commoncfg.Secret      `yaml:"rocketchat_token_id,omitempty" json:"rocketchat_token_id,omitempty"`
	RocketchatTokenIDFile    string                 `yaml:"rocketchat_token_id_file,omitempty" json:"rocketchat_token_id_file,omitempty"`
	MattermostWebhookURL     *amcommoncfg.SecretURL `yaml:"mattermost_webhook_url,omitempty" json:"mattermost_webhook_url,omitempty"`
	MattermostWebhookURLFile string                 `yaml:"mattermost_webhook_url_file,omitempty" json:"mattermost_webhook_url_file,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for GlobalConfig.
func (c *GlobalConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultGlobalConfig()
	type plain GlobalConfig
	return unmarshal((*plain)(c))
}

// A Route is a node that contains definitions of how to handle alerts.
type Route struct {
	Receiver string `yaml:"receiver,omitempty" json:"receiver,omitempty"`

	// Aggregation names the route's aggregation; if defined in top-level
	// aggregations, it provides the route's grouping and notification options.
	Aggregation string `yaml:"aggregation,omitempty" json:"aggregation,omitempty"`

	GroupByStr []string          `yaml:"group_by,omitempty" json:"group_by,omitempty"`
	GroupBy    []model.LabelName `yaml:"-" json:"-"`
	GroupByAll bool              `yaml:"-" json:"-"`
	// Deprecated. Remove before v1.0 release.
	Match map[string]string `yaml:"match,omitempty" json:"match,omitempty"`
	// Deprecated. Remove before v1.0 release.
	MatchRE             amcommoncfg.MatchRegexps `yaml:"match_re,omitempty" json:"match_re,omitempty"`
	Matchers            amcommoncfg.Matchers     `yaml:"matchers,omitempty" json:"matchers,omitempty"`
	MuteTimeIntervals   []string                 `yaml:"mute_time_intervals,omitempty" json:"mute_time_intervals,omitempty"`
	ActiveTimeIntervals []string                 `yaml:"active_time_intervals,omitempty" json:"active_time_intervals,omitempty"`
	Continue            bool                     `yaml:"continue" json:"continue,omitempty"`
	Routes              []*Route                 `yaml:"routes,omitempty" json:"routes,omitempty"`

	GroupWait      *model.Duration `yaml:"group_wait,omitempty" json:"group_wait,omitempty"`
	GroupInterval  *model.Duration `yaml:"group_interval,omitempty" json:"group_interval,omitempty"`
	RepeatInterval *model.Duration `yaml:"repeat_interval,omitempty" json:"repeat_interval,omitempty"`

	// Labels are attached to a route and inherited by child routes.
	// Values may be Go templates rendered against the current alert group's
	// data. Notification-specific fields such as .NotificationReason are
	// not available; use notification templates for reason-dependent content.
	Labels model.LabelSet `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// AllMatchers returns the route's matchers from match, match_re and matchers,
// sorted.
func (r *Route) AllMatchers() labels.Matchers {
	var matchers labels.Matchers

	// r.Match will be deprecated. This for loop appends matchers.
	for ln, lv := range r.Match {
		matcher, err := labels.NewMatcher(labels.MatchEqual, ln, lv)
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		matchers = append(matchers, matcher)
	}

	// r.MatchRE will be deprecated. This for loop appends regex matchers.
	for ln, lv := range r.MatchRE {
		matcher, err := labels.NewMatcher(labels.MatchRegexp, ln, lv.String())
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		matchers = append(matchers, matcher)
	}

	// We append the new-style matchers. This can be simplified once the deprecated matcher syntax is removed.
	matchers = append(matchers, r.Matchers...)

	sort.Sort(matchers)
	return matchers
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for Route.
func (r *Route) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Route
	if err := unmarshal((*plain)(r)); err != nil {
		return err
	}

	for k := range r.Match {
		if !model.LabelNameRE.MatchString(k) {
			return fmt.Errorf("invalid label name %q", k)
		}
	}

	if err := checkLabelNames(r.Labels, "route labels"); err != nil {
		return err
	}

	var err error
	if r.GroupBy, r.GroupByAll, err = parseGroupBy(r.GroupByStr); err != nil {
		return err
	}

	if err := checkIntervals(r.GroupInterval, r.RepeatInterval); err != nil {
		return err
	}

	if r.Aggregation != "" {
		if err := checkAggregationName(r.Aggregation); err != nil {
			return err
		}
	}

	return nil
}

// inlineOption returns the name of an option set on the route among those a
// named aggregation provides, or the empty string if none is set.
func (r *Route) inlineOption() string {
	switch {
	case r.Receiver != "":
		return "receiver"
	case r.GroupByStr != nil:
		return "group_by"
	case r.GroupWait != nil:
		return "group_wait"
	case r.GroupInterval != nil:
		return "group_interval"
	case r.RepeatInterval != nil:
		return "repeat_interval"
	case len(r.MuteTimeIntervals) > 0:
		return "mute_time_intervals"
	case len(r.ActiveTimeIntervals) > 0:
		return "active_time_intervals"
	case len(r.Labels) > 0:
		return "labels"
	}
	return ""
}

// parseGroupBy parses a group_by list into label names, or into the wildcard
// grouping by all labels. An empty, non-nil list means grouping by nothing.
func parseGroupBy(groupByStr []string) ([]model.LabelName, bool, error) {
	var (
		groupBy    []model.LabelName
		groupByAll bool
	)
	for _, l := range groupByStr {
		if l == "..." {
			groupByAll = true
			continue
		}
		labelName := model.LabelName(l)
		if !compat.IsValidLabelName(labelName) {
			return nil, false, fmt.Errorf("invalid label name %q in group_by list", l)
		}
		groupBy = append(groupBy, labelName)
	}

	if groupByStr != nil && len(groupByStr) == 0 {
		groupBy = make([]model.LabelName, 0)
	}

	if len(groupBy) > 0 && groupByAll {
		return nil, false, errors.New("cannot have wildcard group_by (`...`) and other labels at the same time")
	}

	seen := map[model.LabelName]struct{}{}
	for _, ln := range groupBy {
		if _, ok := seen[ln]; ok {
			return nil, false, fmt.Errorf("duplicated label %q in group_by", ln)
		}
		seen[ln] = struct{}{}
	}
	return groupBy, groupByAll, nil
}

// checkLabelNames returns an error if a label name is invalid; where names
// the labels in the error.
func checkLabelNames(labels model.LabelSet, where string) error {
	for k := range labels {
		if !compat.IsValidLabelName(k) {
			return fmt.Errorf("invalid label name %q in %s", k, where)
		}
	}
	return nil
}

// checkIntervals returns an error if a set interval is zero.
func checkIntervals(groupInterval, repeatInterval *model.Duration) error {
	if groupInterval != nil && time.Duration(*groupInterval) == time.Duration(0) {
		return errors.New("group_interval cannot be zero")
	}
	if repeatInterval != nil && time.Duration(*repeatInterval) == time.Duration(0) {
		return errors.New("repeat_interval cannot be zero")
	}
	return nil
}

// aggregationNameRE restricts aggregation names so that they never collide
// with route keys, which contain "{".
var aggregationNameRE = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// derivedAggregationIDRE matches the 16-digit hexadecimal identifiers of
// derived aggregations.
var derivedAggregationIDRE = regexp.MustCompile(`^[0-9a-fA-F]{16}$`)

func checkAggregationName(name string) error {
	if !aggregationNameRE.MatchString(name) {
		return fmt.Errorf("invalid aggregation name %q: use letters, digits, '_', '.' and '-'", name)
	}
	if derivedAggregationIDRE.MatchString(name) {
		return fmt.Errorf("invalid aggregation name %q: 16-digit hexadecimal names are reserved for derived aggregations", name)
	}
	return nil
}

// Aggregation is a named set of grouping and notification options that routes
// can reference to share their alert groups.
type Aggregation struct {
	Name     string `yaml:"name" json:"name"`
	Receiver string `yaml:"receiver" json:"receiver"`

	GroupByStr []string          `yaml:"group_by" json:"group_by"`
	GroupBy    []model.LabelName `yaml:"-" json:"-"`
	GroupByAll bool              `yaml:"-" json:"-"`

	GroupWait      *model.Duration `yaml:"group_wait,omitempty" json:"group_wait,omitempty"`
	GroupInterval  *model.Duration `yaml:"group_interval,omitempty" json:"group_interval,omitempty"`
	RepeatInterval *model.Duration `yaml:"repeat_interval,omitempty" json:"repeat_interval,omitempty"`

	MuteTimeIntervals   []string `yaml:"mute_time_intervals,omitempty" json:"mute_time_intervals,omitempty"`
	ActiveTimeIntervals []string `yaml:"active_time_intervals,omitempty" json:"active_time_intervals,omitempty"`

	// Labels are attached to the alert groups of the aggregation, like the
	// labels of a route.
	Labels model.LabelSet `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for Aggregation.
func (a *Aggregation) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Aggregation
	if err := unmarshal((*plain)(a)); err != nil {
		return err
	}
	if a.Name == "" {
		return errors.New("missing name in aggregation")
	}
	if err := checkAggregationName(a.Name); err != nil {
		return err
	}
	if a.Receiver == "" {
		return fmt.Errorf("missing receiver in aggregation %q", a.Name)
	}
	if a.GroupByStr == nil {
		return fmt.Errorf("missing group_by in aggregation %q", a.Name)
	}
	var err error
	if a.GroupBy, a.GroupByAll, err = parseGroupBy(a.GroupByStr); err != nil {
		return fmt.Errorf("aggregation %q: %w", a.Name, err)
	}
	if err := checkLabelNames(a.Labels, "aggregation labels"); err != nil {
		return fmt.Errorf("aggregation %q: %w", a.Name, err)
	}
	if err := checkIntervals(a.GroupInterval, a.RepeatInterval); err != nil {
		return fmt.Errorf("aggregation %q: %w", a.Name, err)
	}
	return nil
}

// Receiver configuration provides configuration on how to contact a receiver.
type Receiver struct {
	// A unique identifier for this receiver.
	Name string `yaml:"name" json:"name"`
	// Labels attached to this receiver for querying and filtering.
	Labels map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`

	DiscordConfigs    []*discord.DiscordConfig       `yaml:"discord_configs,omitempty" json:"discord_configs,omitempty"`
	EmailConfigs      []*email.EmailConfig           `yaml:"email_configs,omitempty" json:"email_configs,omitempty"`
	IncidentioConfigs []*incidentio.IncidentioConfig `yaml:"incidentio_configs,omitempty" json:"incidentio_configs,omitempty"`
	PagerdutyConfigs  []*pagerduty.PagerdutyConfig   `yaml:"pagerduty_configs,omitempty" json:"pagerduty_configs,omitempty"`
	SlackConfigs      []*slack.SlackConfig           `yaml:"slack_configs,omitempty" json:"slack_configs,omitempty"`
	WebhookConfigs    []*webhook.WebhookConfig       `yaml:"webhook_configs,omitempty" json:"webhook_configs,omitempty"`
	OpsGenieConfigs   []*opsgenie.OpsGenieConfig     `yaml:"opsgenie_configs,omitempty" json:"opsgenie_configs,omitempty"`
	WechatConfigs     []*wechat.WechatConfig         `yaml:"wechat_configs,omitempty" json:"wechat_configs,omitempty"`
	PushoverConfigs   []*pushover.PushoverConfig     `yaml:"pushover_configs,omitempty" json:"pushover_configs,omitempty"`
	VictorOpsConfigs  []*victorops.VictorOpsConfig   `yaml:"victorops_configs,omitempty" json:"victorops_configs,omitempty"`
	SNSConfigs        []*sns.SNSConfig               `yaml:"sns_configs,omitempty" json:"sns_configs,omitempty"`
	TelegramConfigs   []*telegram.TelegramConfig     `yaml:"telegram_configs,omitempty" json:"telegram_configs,omitempty"`
	WebexConfigs      []*webex.WebexConfig           `yaml:"webex_configs,omitempty" json:"webex_configs,omitempty"`
	MSTeamsConfigs    []*msteams.MSTeamsConfig       `yaml:"msteams_configs,omitempty" json:"msteams_configs,omitempty"`
	MSTeamsV2Configs  []*msteamsv2.MSTeamsV2Config   `yaml:"msteamsv2_configs,omitempty" json:"msteamsv2_configs,omitempty"`
	JiraConfigs       []*jira.JiraConfig             `yaml:"jira_configs,omitempty" json:"jira_configs,omitempty"`
	RocketchatConfigs []*rocketchat.RocketchatConfig `yaml:"rocketchat_configs,omitempty" json:"rocketchat_configs,omitempty"`
	MattermostConfigs []*mattermost.MattermostConfig `yaml:"mattermost_configs,omitempty" json:"mattermost_configs,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface for Receiver.
func (c *Receiver) UnmarshalYAML(unmarshal func(any) error) error {
	type plain Receiver
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	if c.Name == "" {
		return errors.New("missing name in receiver")
	}
	if c.Labels == nil {
		c.Labels = make(map[string]string)
	}
	if v, ok := c.Labels["name"]; ok && v != c.Name {
		return fmt.Errorf("receiver label \"name\" must match receiver name %q, got %q", c.Name, v)
	}
	c.Labels["name"] = c.Name
	return nil
}
