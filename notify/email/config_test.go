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
	"net/mail"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestEmailToIsPresent(t *testing.T) {
	in := `
to: ''
`
	var cfg EmailConfig
	err := yaml.UnmarshalStrict([]byte(in), &cfg)

	expected := "missing to address in email config"

	if err == nil {
		t.Fatalf("no error returned, expected:\n%v", expected)
	}
	if err.Error() != expected {
		t.Errorf("\nexpected:\n%v\ngot:\n%v", expected, err.Error())
	}
}

func TestEmailHeadersCollision(t *testing.T) {
	in := `
to: 'to@email.com'
headers:
  Subject: 'Alert'
  sUbject: 'New Alert'
`
	var cfg EmailConfig
	err := yaml.UnmarshalStrict([]byte(in), &cfg)

	expected := "duplicate header \"Subject\" in email config"

	if err == nil {
		t.Fatalf("no error returned, expected:\n%v", expected)
	}
	if err.Error() != expected {
		t.Errorf("\nexpected:\n%v\ngot:\n%v", expected, err.Error())
	}
}

func TestEmailToAllowsMultipleAdresses(t *testing.T) {
	in := `
to: 'a@example.com, ,b@example.com,c@example.com'
`
	var cfg EmailConfig
	err := yaml.UnmarshalStrict([]byte(in), &cfg)
	if err != nil {
		t.Fatal(err)
	}

	expected := []*mail.Address{
		{Address: "a@example.com"},
		{Address: "b@example.com"},
		{Address: "c@example.com"},
	}

	res, err := mail.ParseAddressList(cfg.To)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(res, expected) {
		t.Fatalf("expected %v, got %v", expected, res)
	}
}

func TestEmailDisallowMalformed(t *testing.T) {
	in := `
to: 'a@'
`
	var cfg EmailConfig
	err := yaml.UnmarshalStrict([]byte(in), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mail.ParseAddressList(cfg.To)
	if err == nil {
		t.Fatalf("no error returned, expected:\n%v", "mail: no angle-addr")
	}
}

func TestEmailConfig_UnmarshalYAML(t *testing.T) {
	testConfig := []struct {
		name     string
		in       string
		expected error
	}{
		{
			name: "with basic config - it succeeds",
			in: `
to: foobar@example.com
headers: {X-Custom-Header: CustomValue}
`,
		},
		{
			name: "with empty to address - it fails",
			in: `
to: ''`,
			expected: errors.New("missing to address in email config"),
		},
		{
			name: "with correct threading - it succeeds",
			in: `
to: foobar@example.com
threading:
  enabled: true
  thread_by_date: daily
`,
		},
		{
			name: "with invalid threading - it fails",
			in: `
to: foobar@example.com
threading:
  enabled: true
  thread_by_date: weekly
`,
			expected: errors.New("threading.thread_by_date must be either 'none' or 'daily'"),
		},
		{
			name: "with duplicate headers - it fails",
			in: `
to: foobar@example.com
headers: {X-Custom-Header: CustomValue, X-CUSTOM-HEADER: AnotherValue}
`,
			expected: errors.New("duplicate header \"X-Custom-Header\" in email config"),
		},
	}

	for _, tt := range testConfig {
		t.Run(tt.name, func(t *testing.T) {
			var cfg EmailConfig
			err := yaml.UnmarshalStrict([]byte(tt.in), &cfg)

			require.Equal(t, tt.expected, err)
		})
	}
}

func TestEmailXOAuth2Validation(t *testing.T) {
	for _, tc := range []struct {
		title  string
		in     string
		errMsg string
	}{
		{
			title: "static token",
			in:    "to: 'a@example.com'\nauth_username: u\nauth_token: t\n",
		},
		{
			title: "oauth2",
			in:    "to: 'a@example.com'\nauth_username: u\noauth2:\n  client_id: c\n  client_secret: s\n  token_url: https://login.example.com/token\n",
		},
		{
			title:  "token and token file",
			in:     "to: 'a@example.com'\nauth_token: t\nauth_token_file: /tmp/t\n",
			errMsg: "at most one of auth_token & auth_token_file must be configured",
		},
		{
			title:  "token and oauth2",
			in:     "to: 'a@example.com'\nauth_token_file: /tmp/t\noauth2:\n  client_id: c\n  token_url: https://login.example.com/token\n",
			errMsg: "at most one of auth_token, auth_token_file & oauth2 must be configured",
		},
		{
			title:  "token and password",
			in:     "to: 'a@example.com'\nauth_token: t\nauth_password_file: /tmp/p\n",
			errMsg: "cannot be combined with auth_password",
		},
		{
			title:  "token and identity",
			in:     "to: 'a@example.com'\nauth_token: t\nauth_identity: i\n",
			errMsg: "cannot be combined with auth_password",
		},
		{
			title:  "oauth2 without client id",
			in:     "to: 'a@example.com'\noauth2:\n  token_url: https://login.example.com/token\n",
			errMsg: "oauth2 client_id must be configured",
		},
		{
			title:  "oauth2 without token url",
			in:     "to: 'a@example.com'\noauth2:\n  client_id: c\n",
			errMsg: "oauth2 token_url must be configured",
		},
		{
			title:  "oauth2 with two client secrets",
			in:     "to: 'a@example.com'\noauth2:\n  client_id: c\n  client_secret: s\n  client_secret_file: /tmp/s\n  token_url: https://login.example.com/token\n",
			errMsg: "at most one of oauth2 client_secret & client_secret_file must be configured",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			var cfg EmailConfig
			err := yaml.UnmarshalStrict([]byte(tc.in), &cfg)
			if tc.errMsg == "" {
				require.NoError(t, err)
				require.True(t, cfg.UsesXOAuth2())
				return
			}
			require.ErrorContains(t, err, tc.errMsg)
		})
	}
}
