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
	"errors"
	"fmt"
	"net/url"

	commoncfg "github.com/prometheus/common/config"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
)

const defaultAPIURL = "https://api.farazsms.com"

// DefaultFarazSMSConfig defines default values for Faraz SMS configurations.
var DefaultFarazSMSConfig = FarazSMSConfig{
	NotifierConfig: amcommoncfg.NotifierConfig{
		VSendResolved: true,
	},
	Message:      `{{ template "farazsms.default.message" . }}`,
	NumberFormat: "english",
}

// FarazSMSConfig configures notifications via the Faraz SMS REST API.
type FarazSMSConfig struct {
	amcommoncfg.NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`

	APIURL       *amcommoncfg.URL `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	APIKey       commoncfg.Secret `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	APIKeyFile   string           `yaml:"api_key_file,omitempty" json:"api_key_file,omitempty"`
	LineNumber   string           `yaml:"line_number,omitempty" json:"line_number,omitempty"`
	Recipients   []string         `yaml:"recipients,omitempty" json:"recipients,omitempty"`
	Message      string           `yaml:"message,omitempty" json:"message,omitempty"`
	NumberFormat string           `yaml:"number_format,omitempty" json:"number_format,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *FarazSMSConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultFarazSMSConfig
	type plain FarazSMSConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	return c.Validate()
}

// Validate checks the FarazSMSConfig for correctness.
func (c *FarazSMSConfig) Validate() error {
	if c.APIKey == "" && c.APIKeyFile == "" {
		return errors.New("one of api_key or api_key_file must be configured")
	}
	if c.APIKey != "" && c.APIKeyFile != "" {
		return errors.New("at most one of api_key & api_key_file must be configured")
	}
	if c.LineNumber == "" {
		return errors.New("missing line_number in Faraz SMS config")
	}
	if len(c.Recipients) == 0 {
		return errors.New("missing recipients in Faraz SMS config")
	}
	if c.NumberFormat != "" && c.NumberFormat != "english" && c.NumberFormat != "persian" {
		return fmt.Errorf("invalid number_format %q: must be english or persian", c.NumberFormat)
	}
	if c.APIURL == nil {
		u, err := url.Parse(defaultAPIURL)
		if err != nil {
			return err
		}
		c.APIURL = &amcommoncfg.URL{URL: u}
	}
	return nil
}
