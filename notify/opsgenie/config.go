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

package opsgenie

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	tmpltext "text/template"

	commoncfg "github.com/prometheus/common/config"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/template"
)

// DefaultOpsGenieConfig defines default values for OpsGenie configurations.
var DefaultOpsGenieConfig = OpsGenieConfig{
	NotifierConfig: amcommoncfg.NotifierConfig{
		VSendResolved: true,
	},
	Message:     `{{ template "opsgenie.default.message" . }}`,
	Description: `{{ template "opsgenie.default.description" . }}`,
	Source:      `{{ template "opsgenie.default.source" . }}`,
	// TODO: Add a details field with all the alerts.
}

var (
	opsgenieTypeMatcher          = regexp.MustCompile(opsgenieValidTypesRe)
	opsgenieVisibleToTypeMatcher = regexp.MustCompile(opsgenieVisibleToValidTypesRe)
)

// OpsGenieConfig configures notifications via OpsGenie.
type OpsGenieConfig struct {
	amcommoncfg.NotifierConfig `yaml:",inline" json:",inline"`

	HTTPConfig *commoncfg.HTTPClientConfig `yaml:"http_config,omitempty" json:"http_config,omitempty"`

	APIKey       commoncfg.Secret          `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	APIKeyFile   string                    `yaml:"api_key_file,omitempty" json:"api_key_file,omitempty"`
	APIURL       *amcommoncfg.URL          `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Message      string                    `yaml:"message,omitempty" json:"message,omitempty"`
	Description  string                    `yaml:"description,omitempty" json:"description,omitempty"`
	Source       string                    `yaml:"source,omitempty" json:"source,omitempty"`
	Details      map[string]string         `yaml:"details,omitempty" json:"details,omitempty"`
	Entity       string                    `yaml:"entity,omitempty" json:"entity,omitempty"`
	Responders   []OpsGenieConfigResponder `yaml:"responders,omitempty" json:"responders,omitempty"`
	VisibleTo    []OpsGenieConfigVisibleTo `yaml:"visible_to,omitempty" json:"visible_to,omitempty"`
	Actions      string                    `yaml:"actions,omitempty" json:"actions,omitempty"`
	Tags         string                    `yaml:"tags,omitempty" json:"tags,omitempty"`
	Note         string                    `yaml:"note,omitempty" json:"note,omitempty"`
	Priority     string                    `yaml:"priority,omitempty" json:"priority,omitempty"`
	UpdateAlerts bool                      `yaml:"update_alerts,omitempty" json:"update_alerts,omitempty"`
}

const (
	opsgenieValidTypesRe          = `^(team|teams|user|escalation|schedule)$`
	opsgenieVisibleToValidTypesRe = `^(team|user)$`
)

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *OpsGenieConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultOpsGenieConfig
	type plain OpsGenieConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	return c.Validate()
}

// Validate checks the OpsGenieConfig for correctness.
func (c *OpsGenieConfig) Validate() error {
	if c.APIKey != "" && len(c.APIKeyFile) > 0 {
		return errors.New("at most one of api_key & api_key_file must be configured")
	}

	for _, r := range c.Responders {
		if r.ID == "" && r.Username == "" && r.Name == "" {
			return fmt.Errorf("opsGenieConfig responder %v has to have at least one of id, username or name specified", r)
		}

		isTemplated, err := amcommoncfg.ContainsTemplating(r.Type)
		if err != nil {
			return fmt.Errorf("opsGenieConfig responder %v type contains invalid template syntax: %w", r, err)
		}
		if !isTemplated {
			r.Type = strings.ToLower(r.Type)
			if !opsgenieTypeMatcher.MatchString(r.Type) {
				return fmt.Errorf("opsGenieConfig responder %v type does not match valid options %s", r, opsgenieValidTypesRe)
			}
		}
	}

	for _, v := range c.VisibleTo {
		set := 0
		for _, f := range []string{v.ID, v.Name, v.Username} {
			if f != "" {
				set++
			}
		}
		if set != 1 {
			return fmt.Errorf("opsGenieConfig visible_to entry %v has to have exactly one of id, username or name specified", v)
		}

		isTemplated, err := containsTemplating(v.Type)
		if err != nil {
			return fmt.Errorf("opsGenieConfig visible_to entry %v type contains invalid template syntax: %w", v, err)
		}
		if isTemplated {
			// The rendered type is checked when the notification is built.
			continue
		}
		if !opsgenieVisibleToTypeMatcher.MatchString(strings.ToLower(v.Type)) {
			return fmt.Errorf("opsGenieConfig visible_to entry %v type does not match valid options %s", v, opsgenieVisibleToValidTypesRe)
		}
		if err := v.checkIdentifier(strings.ToLower(v.Type)); err != nil {
			return fmt.Errorf("opsGenieConfig visible_to entry %v: %w", v, err)
		}
	}

	return nil
}

// containsTemplating reports whether s uses template syntax. Unlike
// amcommoncfg.ContainsTemplating it parses with the notification template
// functions, so templates that call helpers such as toLower are accepted.
func containsTemplating(s string) (bool, error) {
	if !strings.Contains(s, "{{") {
		return false, nil
	}
	_, err := tmpltext.New("").Funcs(tmpltext.FuncMap(template.DefaultFuncs)).Parse(s)
	return true, err
}

// checkIdentifier verifies that the identifier fits the visibility type
// (already lower-cased): a team is addressed by id or name and a user by id
// or username.
func (v OpsGenieConfigVisibleTo) checkIdentifier(typ string) error {
	switch {
	case typ == "team" && v.Username != "":
		return errors.New("a team has to be identified by id or name, not username")
	case typ == "user" && v.Name != "":
		return errors.New("a user has to be identified by id or username, not name")
	}
	return nil
}

type OpsGenieConfigResponder struct {
	// One of those 3 should be filled.
	ID       string `yaml:"id,omitempty" json:"id,omitempty"`
	Name     string `yaml:"name,omitempty" json:"name,omitempty"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`

	// team, user, escalation, schedule etc.
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
}

// OpsGenieConfigVisibleTo is a team or user the alert is made visible to
// without notifying them. It is kept apart from OpsGenieConfigResponder
// because the two accept different types.
type OpsGenieConfigVisibleTo struct {
	// Exactly one of those 3 should be filled.
	ID       string `yaml:"id,omitempty" json:"id,omitempty"`
	Name     string `yaml:"name,omitempty" json:"name,omitempty"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`

	// team or user.
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
}
