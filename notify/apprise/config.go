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
	"errors"
	"strings"

	commoncfg "github.com/prometheus/common/config"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
)

// DefaultAppriseConfig defines default values for Apprise configurations.
var DefaultAppriseConfig = AppriseConfig{
	NotifierConfig: amcommoncfg.NotifierConfig{
		VSendResolved: true,
	},
	Title:   `{{ template "apprise.default.title" . }}`,
	Message: `{{ template "apprise.default.message" . }}`,
	Type:    `{{ template "apprise.default.type" . }}`,
	Format:  "text",
}

// AppriseConfig configures notifications via Apprise.
type AppriseConfig struct {
	amcommoncfg.NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`

	// URL is the base address of the Apprise Server.
	URL *amcommoncfg.SecretURL `yaml:"url,omitempty" json:"url,omitempty"`

	// ConfigID is the ID of the configuration saved on the Apprise Server.
	ConfigID     commoncfg.Secret `yaml:"config_id,omitempty" json:"config_id,omitempty"`
	ConfigIDFile string           `yaml:"config_id_file,omitempty" json:"config_id_file,omitempty"`

	// Tags selects which services of the saved configuration are notified.
	Tags string `yaml:"tags,omitempty" json:"tags,omitempty"`

	Title   string `yaml:"title,omitempty" json:"title,omitempty"`
	Message string `yaml:"message,omitempty" json:"message,omitempty"`
	Type    string `yaml:"type,omitempty" json:"type,omitempty"`
	Format  string `yaml:"format,omitempty" json:"format,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *AppriseConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultAppriseConfig
	type plain AppriseConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	return c.Validate()
}

// Validate checks the AppriseConfig for correctness.
func (c *AppriseConfig) Validate() error {
	if c.URL == nil {
		return errors.New("missing url on apprise_config")
	}
	if c.ConfigID == "" && c.ConfigIDFile == "" {
		return errors.New("one of config_id or config_id_file must be configured")
	}
	if c.ConfigID != "" && c.ConfigIDFile != "" {
		return errors.New("at most one of config_id & config_id_file must be configured")
	}
	if c.ConfigID != "" && !validConfigID(string(c.ConfigID)) {
		return errors.New("config_id is empty or invalid")
	}
	if c.Format != "text" &&
		c.Format != "markdown" &&
		c.Format != "html" {
		return errors.New("unknown format on apprise_config, must be text, markdown or html")
	}
	return nil
}

// validConfigID returns false for values which would change the address the
// notification is sent to.
func validConfigID(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && id != "." && id != ".."
}
