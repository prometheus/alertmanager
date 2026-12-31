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

package email

import (
	"errors"
	"fmt"
	"net/textproto"
	"slices"

	commoncfg "github.com/prometheus/common/config"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
)

var (

	// DefaultEmailConfig defines default values for Email configurations.
	DefaultEmailConfig = EmailConfig{
		NotifierConfig: amcommoncfg.NotifierConfig{
			VSendResolved: false,
		},
		HTML: `{{ template "email.default.html" . }}`,
		Text: ``,
	}

	// DefaultEmailSubject defines the default Subject header of an Email.
	DefaultEmailSubject = `{{ template "email.default.subject" . }}`
)

// EmailConfig configures notifications via mail.
type EmailConfig struct {
	amcommoncfg.NotifierConfig `yaml:",inline" json:",inline"`

	// Email address to notify.
	To               string               `yaml:"to,omitempty" json:"to,omitempty"`
	From             string               `yaml:"from,omitempty" json:"from,omitempty"`
	Hello            string               `yaml:"hello,omitempty" json:"hello,omitempty"`
	Smarthost        amcommoncfg.HostPort `yaml:"smarthost,omitempty" json:"smarthost,omitempty"`
	AuthUsername     string               `yaml:"auth_username,omitempty" json:"auth_username,omitempty"`
	AuthPassword     commoncfg.Secret     `yaml:"auth_password,omitempty" json:"auth_password,omitempty"`
	AuthPasswordFile string               `yaml:"auth_password_file,omitempty" json:"auth_password_file,omitempty"`
	AuthSecret       commoncfg.Secret     `yaml:"auth_secret,omitempty" json:"auth_secret,omitempty"`
	AuthSecretFile   string               `yaml:"auth_secret_file,omitempty" json:"auth_secret_file,omitempty"`
	AuthIdentity     string               `yaml:"auth_identity,omitempty" json:"auth_identity,omitempty"`
	// AuthToken is a static OAuth 2.0 access token used for the XOAUTH2 mechanism.
	AuthToken     commoncfg.Secret `yaml:"auth_token,omitempty" json:"auth_token,omitempty"`
	AuthTokenFile string           `yaml:"auth_token_file,omitempty" json:"auth_token_file,omitempty"`
	// OAuth2 fetches access tokens for the XOAUTH2 mechanism from a token endpoint.
	OAuth2     *commoncfg.OAuth2    `yaml:"oauth2,omitempty" json:"oauth2,omitempty"`
	Headers    map[string]string    `yaml:"headers,omitempty" json:"headers,omitempty"`
	HTML       string               `yaml:"html,omitempty" json:"html,omitempty"`
	Text       string               `yaml:"text,omitempty" json:"text,omitempty"`
	RequireTLS *bool                `yaml:"require_tls,omitempty" json:"require_tls,omitempty"`
	TLSConfig  *commoncfg.TLSConfig `yaml:"tls_config,omitempty" json:"tls_config,omitempty"`
	// ForceImplicitTLS controls whether to use implicit TLS (direct TLS connection).
	// true: force use of implicit TLS (direct TLS connection)
	// false: force disable implicit TLS (use explicit TLS/STARTTLS if required)
	// nil (default): auto-detect based on port (465=implicit, other=explicit) for backward compatibility
	ForceImplicitTLS *bool           `yaml:"force_implicit_tls,omitempty" json:"force_implicit_tls,omitempty"`
	Threading        ThreadingConfig `yaml:"threading,omitempty" json:"threading,omitempty"`
}

// ValidateOAuth2 checks the fields of an OAuth 2.0 client configuration that
// are needed to fetch a token.
func ValidateOAuth2(o *commoncfg.OAuth2) error {
	if o == nil {
		return nil
	}
	if o.ClientID == "" {
		return errors.New("oauth2 client_id must be configured")
	}
	if o.TokenURL == "" {
		return errors.New("oauth2 token_url must be configured")
	}
	if o.ClientSecret != "" && o.ClientSecretFile != "" {
		return errors.New("at most one of oauth2 client_secret & client_secret_file must be configured")
	}
	return nil
}

// UsesXOAuth2 reports whether the configuration provides credentials for the
// XOAUTH2 mechanism.
func (c *EmailConfig) UsesXOAuth2() bool {
	return len(c.AuthToken) > 0 || len(c.AuthTokenFile) > 0 || c.OAuth2 != nil
}

// ThreadingConfig configures mail threading.
type ThreadingConfig struct {
	Enabled      bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ThreadByDate string `yaml:"thread_by_date,omitempty" json:"thread_by_date,omitempty"`
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *EmailConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultEmailConfig
	type plain EmailConfig
	if err := unmarshal((*plain)(c)); err != nil {
		return err
	}
	// Header names are case insensitive. The normalization loop below
	// detects duplicates and builds a canonical header map in one pass.
	// Both the detection and the normalization stay here rather than in
	// Validate to avoid iterating over the headers a second time.
	normalizedHeaders := map[string]string{}
	for h, v := range c.Headers {
		normalized := textproto.CanonicalMIMEHeaderKey(h)
		if _, ok := normalizedHeaders[normalized]; ok {
			return fmt.Errorf("duplicate header %q in email config", normalized)
		}
		normalizedHeaders[normalized] = v
	}
	c.Headers = normalizedHeaders

	return c.Validate()
}

func (c *EmailConfig) Validate() error {
	if c.To == "" {
		return errors.New("missing to address in email config")
	}

	if len(c.AuthToken) > 0 && len(c.AuthTokenFile) > 0 {
		return errors.New("at most one of auth_token & auth_token_file must be configured")
	}

	if (len(c.AuthToken) > 0 || len(c.AuthTokenFile) > 0) && c.OAuth2 != nil {
		return errors.New("at most one of auth_token, auth_token_file & oauth2 must be configured")
	}

	if err := ValidateOAuth2(c.OAuth2); err != nil {
		return err
	}

	if c.UsesXOAuth2() && (len(c.AuthPassword) > 0 || len(c.AuthPasswordFile) > 0 || len(c.AuthSecret) > 0 || len(c.AuthSecretFile) > 0 || c.AuthIdentity != "") {
		return errors.New("auth_token, auth_token_file and oauth2 cannot be combined with auth_password, auth_password_file, auth_secret, auth_secret_file or auth_identity")
	}

	if c.Threading.Enabled {
		if _, ok := c.Headers["References"]; ok {
			return errors.New("conflicting configuration: threading.enabled conflicts with custom References header")
		}
		if _, ok := c.Headers["In-Reply-To"]; ok {
			return errors.New("conflicting configuration: threading.enabled conflicts with custom In-Reply-To header")
		}
		if !slices.Contains([]string{"none", "daily"}, c.Threading.ThreadByDate) {
			return errors.New("threading.thread_by_date must be either 'none' or 'daily'")
		}
	}

	return nil
}
