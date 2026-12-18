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
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/template"
)

func TestXOAuth2AuthStart(t *testing.T) {
	a := newXOAuth2Auth("someuser@example.com", "ya29.vF9dft4qmTc2Nvb3RlckBhdHRhdmlzdGEuY29tCg")
	proto, resp, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.com", TLS: true})
	require.NoError(t, err)
	require.Equal(t, "XOAUTH2", proto)
	require.Equal(t, "user=someuser@example.com\x01auth=Bearer ya29.vF9dft4qmTc2Nvb3RlckBhdHRhdmlzdGEuY29tCg\x01\x01", string(resp))
}

func TestXOAuth2AuthRefusesCleartext(t *testing.T) {
	a := newXOAuth2Auth("user", "token")

	_, _, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.com", TLS: false})
	require.Error(t, err)

	for _, name := range []string{"localhost", "127.0.0.1", "::1"} {
		_, _, err := a.Start(&smtp.ServerInfo{Name: name, TLS: false})
		require.NoError(t, err, name)
	}
}

func TestXOAuth2AuthNext(t *testing.T) {
	a := newXOAuth2Auth("user", "token")

	// A server error challenge must be answered with an empty response.
	resp, err := a.Next([]byte(`{"status":"401","schemes":"Bearer","scope":"https://mail.google.com/"}`), true)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp)

	resp, err = a.Next(nil, false)
	require.NoError(t, err)
	require.Nil(t, resp)
}

// fakeSMTPServer is a minimal SMTP server which only understands AUTH XOAUTH2.
type fakeSMTPServer struct {
	l          net.Listener
	mechanisms string
	// validToken is the only access token the server accepts.
	validToken string

	mtx       sync.Mutex
	initials  []string
	followups []string
	messages  []string
	wg        sync.WaitGroup
}

func newFakeSMTPServer(t *testing.T, mechanisms, validToken string) *fakeSMTPServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeSMTPServer{l: l, mechanisms: mechanisms, validToken: validToken}
	s.wg.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.wg.Go(func() { s.serve(conn) })
		}
	})
	t.Cleanup(func() {
		l.Close()
		s.wg.Wait()
	})
	return s
}

func (s *fakeSMTPServer) hostPort() amcommoncfg.HostPort {
	addr := s.l.Addr().(*net.TCPAddr)
	return amcommoncfg.HostPort{Host: addr.IP.String(), Port: strconv.Itoa(addr.Port)}
}

func (s *fakeSMTPServer) serve(conn net.Conn) {
	defer conn.Close()
	tp := textproto.NewConn(conn)
	_ = tp.PrintfLine("220 fake ESMTP")
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(cmd) {
		case "EHLO", "HELO":
			_ = tp.PrintfLine("250-fake")
			_ = tp.PrintfLine("250 AUTH %s", s.mechanisms)
		case "AUTH":
			mech, initial, _ := strings.Cut(arg, " ")
			if mech != "XOAUTH2" {
				_ = tp.PrintfLine("504 unsupported mechanism")
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(initial)
			if err != nil {
				_ = tp.PrintfLine("501 bad base64")
				continue
			}
			s.mtx.Lock()
			s.initials = append(s.initials, string(raw))
			s.mtx.Unlock()
			if strings.HasSuffix(string(raw), "auth=Bearer "+s.validToken+"\x01\x01") {
				_ = tp.PrintfLine("235 2.7.0 Accepted")
				continue
			}
			challenge, _ := json.Marshal(map[string]string{"status": "401", "schemes": "Bearer", "scope": "https://mail.google.com/"})
			_ = tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString(challenge))
			followup, err := tp.ReadLine()
			if err != nil {
				return
			}
			s.mtx.Lock()
			s.followups = append(s.followups, followup)
			s.mtx.Unlock()
			_ = tp.PrintfLine("535 5.7.8 Username and Password not accepted")
		case "MAIL", "RCPT":
			_ = tp.PrintfLine("250 OK")
		case "DATA":
			_ = tp.PrintfLine("354 go ahead")
			body, err := tp.ReadDotLines()
			if err != nil {
				return
			}
			s.mtx.Lock()
			s.messages = append(s.messages, strings.Join(body, "\n"))
			s.mtx.Unlock()
			_ = tp.PrintfLine("250 queued")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("250 OK")
		}
	}
}

func (s *fakeSMTPServer) snapshot() (initials, followups, messages []string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return append([]string(nil), s.initials...), append([]string(nil), s.followups...), append([]string(nil), s.messages...)
}

// tokenServer is a fake OAuth 2.0 token endpoint.
type tokenServer struct {
	*httptest.Server
	requests  atomic.Int32
	expiresIn int
	// form holds the form of the last request.
	mtx  sync.Mutex
	form map[string][]string
}

func newTokenServer(t *testing.T, expiresIn int) *tokenServer {
	t.Helper()
	ts := &tokenServer{expiresIn: expiresIn}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ts.requests.Add(1)
		_ = r.ParseForm()
		user, pass, _ := r.BasicAuth()
		ts.mtx.Lock()
		ts.form = r.Form
		if user != "" || pass != "" {
			ts.form["basic_auth"] = []string{user + ":" + pass}
		}
		ts.mtx.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "token-" + strconv.Itoa(int(n)),
			"token_type":   "Bearer",
			"expires_in":   ts.expiresIn,
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func newTestEmail(cfg *EmailConfig) *Email {
	return &Email{conf: cfg, tmpl: &template.Template{}, logger: promslog.NewNopLogger(), oauth2Timeout: defaultOAuth2TokenTimeout}
}

func TestEmailAuthXOAuth2(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("file-token\n"), 0o600))

	for _, tc := range []struct {
		title  string
		cfg    EmailConfig
		mechs  string
		token  string
		errMsg string
	}{
		{
			title: "static token",
			cfg:   EmailConfig{AuthUsername: "u", AuthToken: "static-token"},
			mechs: "XOAUTH2",
			token: "static-token",
		},
		{
			title: "static token from file",
			cfg:   EmailConfig{AuthUsername: "u", AuthTokenFile: tokenFile},
			mechs: "XOAUTH2",
			token: "file-token",
		},
		{
			title: "XOAUTH2 selected after mechanisms without credentials",
			cfg:   EmailConfig{AuthUsername: "u", AuthToken: "static-token"},
			mechs: "PLAIN LOGIN XOAUTH2 OAUTHBEARER",
			token: "static-token",
		},
		{
			title:  "token file does not exist",
			cfg:    EmailConfig{AuthUsername: "u", AuthTokenFile: filepath.Join(dir, "missing")},
			mechs:  "XOAUTH2",
			errMsg: "could not read",
		},
		{
			title:  "no token configured",
			cfg:    EmailConfig{AuthUsername: "u", AuthPassword: "pw"},
			mechs:  "XOAUTH2",
			errMsg: "missing token or oauth2 configuration for XOAUTH2 auth mechanism",
		},
		{
			title: "password still used when XOAUTH2 is not configured",
			cfg:   EmailConfig{AuthUsername: "u", AuthPassword: "pw", Smarthost: amcommoncfg.HostPort{Host: "localhost", Port: "25"}},
			mechs: "XOAUTH2 PLAIN",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			a, err := newTestEmail(&tc.cfg).auth(ctx, tc.mechs)
			if tc.errMsg != "" {
				require.ErrorContains(t, err, tc.errMsg)
				return
			}
			require.NoError(t, err)
			proto, resp, err := a.Start(&smtp.ServerInfo{Name: "localhost"})
			require.NoError(t, err)
			if tc.token == "" {
				require.Equal(t, "PLAIN", proto)
				return
			}
			require.Equal(t, "XOAUTH2", proto)
			require.Equal(t, "user=u\x01auth=Bearer "+tc.token+"\x01\x01", string(resp))
		})
	}
}

func xoauth2Token(t *testing.T, e *Email) string {
	t.Helper()
	a, err := e.auth(context.Background(), "XOAUTH2")
	require.NoError(t, err)
	_, resp, err := a.Start(&smtp.ServerInfo{Name: "localhost"})
	require.NoError(t, err)
	_, token, ok := strings.Cut(string(resp), "auth=Bearer ")
	require.True(t, ok)
	return strings.TrimSuffix(token, "\x01\x01")
}

func TestEmailAuthXOAuth2TokenEndpoint(t *testing.T) {
	ts := newTokenServer(t, 3600)
	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2: &commoncfg.OAuth2{
			ClientID:       "my-client",
			ClientSecret:   "my-secret",
			TokenURL:       ts.URL,
			Scopes:         []string{"https://mail.google.com/"},
			EndpointParams: map[string]string{"tenant": "contoso"},
		},
	})

	require.Equal(t, "token-1", xoauth2Token(t, e))
	// The token is valid for an hour so it is reused.
	require.Equal(t, "token-1", xoauth2Token(t, e))
	require.EqualValues(t, 1, ts.requests.Load())

	ts.mtx.Lock()
	defer ts.mtx.Unlock()
	require.Equal(t, []string{"client_credentials"}, ts.form["grant_type"])
	require.Equal(t, []string{"https://mail.google.com/"}, ts.form["scope"])
	require.Equal(t, []string{"contoso"}, ts.form["tenant"])
	require.Equal(t, []string{"my-client:my-secret"}, ts.form["basic_auth"])
}

func TestEmailAuthXOAuth2TokenRefresh(t *testing.T) {
	// A token that expires within the refresh margin is never reused.
	ts := newTokenServer(t, 1)
	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2:       &commoncfg.OAuth2{ClientID: "c", ClientSecret: "s", TokenURL: ts.URL},
	})

	require.Equal(t, "token-1", xoauth2Token(t, e))
	require.Equal(t, "token-2", xoauth2Token(t, e))
	require.EqualValues(t, 2, ts.requests.Load())
}

func TestEmailAuthXOAuth2ClientSecretFile(t *testing.T) {
	ts := newTokenServer(t, 3600)
	secretFile := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("file-secret"), 0o600))
	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2:       &commoncfg.OAuth2{ClientID: "c", ClientSecretFile: secretFile, TokenURL: ts.URL},
	})

	require.Equal(t, "token-1", xoauth2Token(t, e))
	ts.mtx.Lock()
	defer ts.mtx.Unlock()
	require.Equal(t, []string{"c:file-secret"}, ts.form["basic_auth"])
}

func TestEmailAuthXOAuth2TokenEndpointError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2:       &commoncfg.OAuth2{ClientID: "c", ClientSecret: "s", TokenURL: srv.URL},
	})
	_, err := e.auth(context.Background(), "XOAUTH2")
	require.ErrorContains(t, err, "fetch oauth2 token")
	require.ErrorContains(t, err, "invalid_client")
}

func notifyFakeSMTP(t *testing.T, srv *fakeSMTPServer, update func(*EmailConfig)) (*Email, error) {
	t.Helper()
	cfg := &EmailConfig{
		Smarthost:    srv.hostPort(),
		Hello:        "localhost",
		From:         "alertmanager@example.com",
		To:           "alerts@example.com",
		AuthUsername: "alertmanager@example.com",
		HTML:         "HTML body",
		Text:         "Text body",
		Headers:      map[string]string{"Subject": "test"},
	}
	update(cfg)
	tmpl, firingAlert, err := prepare(cfg)
	require.NoError(t, err)
	e := New(cfg, tmpl, promslog.NewNopLogger())
	return e, e.Notify(context.Background(), firingAlert).Err()
}

func TestEmailNotifyXOAuth2StaticToken(t *testing.T) {
	srv := newFakeSMTPServer(t, "LOGIN PLAIN XOAUTH2", "good-token")

	_, err := notifyFakeSMTP(t, srv, func(c *EmailConfig) { c.AuthToken = "good-token" })
	require.NoError(t, err)

	initials, followups, messages := srv.snapshot()
	require.Equal(t, []string{"user=alertmanager@example.com\x01auth=Bearer good-token\x01\x01"}, initials)
	require.Empty(t, followups)
	require.Len(t, messages, 1)
	require.Contains(t, messages[0], "HTML body")
}

func TestEmailNotifyXOAuth2RejectedToken(t *testing.T) {
	srv := newFakeSMTPServer(t, "XOAUTH2", "good-token")

	_, err := notifyFakeSMTP(t, srv, func(c *EmailConfig) { c.AuthToken = "expired-token" })
	require.ErrorContains(t, err, "535")

	initials, followups, messages := srv.snapshot()
	require.Len(t, initials, 1)
	// The client answered the error challenge with an empty line.
	require.Equal(t, []string{""}, followups)
	require.Empty(t, messages)
}

func TestEmailNotifyXOAuth2TokenEndpoint(t *testing.T) {
	ts := newTokenServer(t, 3600)
	srv := newFakeSMTPServer(t, "XOAUTH2", "token-1")

	e, err := notifyFakeSMTP(t, srv, func(c *EmailConfig) {
		c.OAuth2 = &commoncfg.OAuth2{ClientID: "c", ClientSecret: "s", TokenURL: ts.URL}
	})
	require.NoError(t, err)

	// A second notification on the same notifier reuses the cached token.
	_, firingAlert, err := prepare(e.conf)
	require.NoError(t, err)
	require.NoError(t, e.Notify(context.Background(), firingAlert).Err())

	initials, _, messages := srv.snapshot()
	require.Equal(t, []string{
		"user=alertmanager@example.com\x01auth=Bearer token-1\x01\x01",
		"user=alertmanager@example.com\x01auth=Bearer token-1\x01\x01",
	}, initials)
	require.Len(t, messages, 2)
	require.EqualValues(t, 1, ts.requests.Load())
}

func TestEmailNotifyXOAuth2TokenFileRereadPerSend(t *testing.T) {
	srv := newFakeSMTPServer(t, "XOAUTH2", "second-token")
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("first-token"), 0o600))

	e, err := notifyFakeSMTP(t, srv, func(c *EmailConfig) { c.AuthTokenFile = tokenFile })
	require.ErrorContains(t, err, "535")

	require.NoError(t, os.WriteFile(tokenFile, []byte("second-token\n"), 0o600))
	_, firingAlert, err := prepare(e.conf)
	require.NoError(t, err)
	require.NoError(t, e.Notify(context.Background(), firingAlert).Err())
}

func TestEmailNotifyXOAuth2NotAdvertised(t *testing.T) {
	// A server that only offers LOGIN cannot be used with a token only setup.
	srv := newFakeSMTPServer(t, "LOGIN", "good-token")

	_, err := notifyFakeSMTP(t, srv, func(c *EmailConfig) { c.AuthToken = "good-token" })
	require.ErrorContains(t, err, "find auth mechanism")
	require.ErrorContains(t, err, "missing password for LOGIN auth mechanism")
}

func TestEmailAuthXOAuth2StalledTokenEndpoint(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2: &commoncfg.OAuth2{
			ClientID:     "c",
			ClientSecret: "s",
			TokenURL:     srv.URL,
		},
	})

	// The first request stalls on the endpoint and gives up with its context.
	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := e.getAuthToken(ctx1)
		first <- err
	}()

	// A second request queues behind the first and must also return once
	// its own context ends.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	_, err := e.getAuthToken(ctx2)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	cancel1()
	select {
	case err := <-first:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("getAuthToken did not return after its context was canceled")
	}
}

func TestEmailAuthXOAuth2StalledTokenEndpointRecovers(t *testing.T) {
	// Every request stalls until the first token fetch has failed. The OAuth2
	// client can retry with another auth style after the first attempt, so
	// stalling only the first request would let the retry succeed.
	var stall atomic.Bool
	stall.Store(true)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stall.Load() {
			// Accept the request and never answer it.
			<-release
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-token","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2: &commoncfg.OAuth2{
			ClientID:     "c",
			ClientSecret: "s",
			TokenURL:     srv.URL,
		},
	})
	e.oauth2Timeout = 300 * time.Millisecond

	_, err := e.getAuthToken(context.Background())
	require.Error(t, err)
	stall.Store(false)

	// The stalled token request has to end on its own so that the slot is
	// released and a later notification can fetch a token.
	require.Eventually(t, func() bool {
		token, err := e.getAuthToken(context.Background())
		return err == nil && token == "fresh-token"
	}, 5*time.Second, 50*time.Millisecond)
}

func TestEmailAuthXOAuth2CancelReleasesSlot(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-release
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-token","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	e := newTestEmail(&EmailConfig{
		AuthUsername: "u",
		OAuth2: &commoncfg.OAuth2{
			ClientID:     "c",
			ClientSecret: "s",
			TokenURL:     srv.URL,
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := e.getAuthToken(ctx)
		errc <- err
	}()
	require.Eventually(t, func() bool { return requests.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	cancel()
	require.ErrorIs(t, <-errc, context.Canceled)

	// The token request itself has to stop, not just the caller waiting on
	// it, so that a later notification gets the slot long before the timeout.
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		token, err := e.getAuthToken(ctx)
		return err == nil && token == "fresh-token"
	}, 5*time.Second, 50*time.Millisecond)
}
