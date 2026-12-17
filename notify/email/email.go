// Copyright 2019 Prometheus Team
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
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"time"

	commoncfg "github.com/prometheus/common/config"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/template"
)

// Email implements a Notifier for email notifications.
type Email struct {
	conf     *EmailConfig
	tmpl     *template.Template
	logger   *slog.Logger
	hostname string

	// oauth2Sem serializes token requests and guards the fields below. It is
	// a channel so that waiters can give up when their context ends.
	oauth2Once    sync.Once
	oauth2Sem     chan struct{}
	oauth2RT      http.RoundTripper
	oauth2Capture *tokenCapture
	// oauth2Timeout is fixed at construction. oauth2Ctx is the context of the
	// token request in flight, set while oauth2Sem is held.
	oauth2Timeout time.Duration
	oauth2CtxMu   sync.Mutex
	oauth2Ctx     context.Context
}

// New returns a new Email notifier.
func New(c *EmailConfig, t *template.Template, l *slog.Logger) *Email {
	if _, ok := c.Headers["Subject"]; !ok {
		c.Headers["Subject"] = DefaultEmailSubject
	}
	if _, ok := c.Headers["To"]; !ok {
		c.Headers["To"] = c.To
	}
	if _, ok := c.Headers["From"]; !ok {
		c.Headers["From"] = c.From
	}

	h, err := os.Hostname()
	// If we can't get the hostname, we'll use localhost
	if err != nil {
		h = "localhost.localdomain"
	}
	return &Email{conf: c, tmpl: t, logger: l, hostname: h, oauth2Timeout: defaultOAuth2TokenTimeout}
}

// auth resolves a string of authentication mechanisms.
func (n *Email) auth(ctx context.Context, mechs string) (smtp.Auth, error) {
	username := n.conf.AuthUsername

	// If no username is set, keep going without authentication.
	if n.conf.AuthUsername == "" {
		n.logger.Debug("smtp_auth_username is not configured. Attempting to send email without authenticating")
		return nil, nil
	}

	var errs error
	for mech := range strings.SplitSeq(mechs, " ") {
		switch mech {
		case "CRAM-MD5":
			secret, secretErr := n.getAuthSecret()
			if secretErr != nil {
				errs = errors.Join(errs, secretErr)
				continue
			}
			if secret == "" {
				errs = errors.Join(errs, errors.New("missing secret for CRAM-MD5 auth mechanism"))
				continue
			}
			return smtp.CRAMMD5Auth(username, secret), nil
		case "PLAIN":
			password, passwordErr := n.getPassword()
			if passwordErr != nil {
				errs = errors.Join(errs, passwordErr)
				continue
			}
			if password == "" {
				errs = errors.Join(errs, errors.New("missing password for PLAIN auth mechanism"))
				continue
			}
			return smtp.PlainAuth(n.conf.AuthIdentity, username, password, n.conf.Smarthost.Host), nil
		case "LOGIN":
			password, passwordErr := n.getPassword()
			if passwordErr != nil {
				errs = errors.Join(errs, passwordErr)
				continue
			}
			if password == "" {
				errs = errors.Join(errs, errors.New("missing password for LOGIN auth mechanism"))
				continue
			}
			return LoginAuth(username, password), nil
		case "XOAUTH2":
			if !n.conf.UsesXOAuth2() {
				errs = errors.Join(errs, errors.New("missing token or oauth2 configuration for XOAUTH2 auth mechanism"))
				continue
			}
			token, tokenErr := n.getAuthToken(ctx)
			if tokenErr != nil {
				errs = errors.Join(errs, tokenErr)
				continue
			}
			return newXOAuth2Auth(username, token), nil
		default:
			errs = errors.Join(errs, errors.New("unknown auth mechanism: "+mech))
		}
	}
	return nil, errs
}

// Notify implements the Notifier interface.
func (n *Email) Notify(ctx context.Context, as ...*alert.Alert) notify.NotifyVerdict {
	var (
		c       *smtp.Client
		conn    net.Conn
		err     error
		success = false
	)
	// Determine whether to use Implicit TLS
	var useImplicitTLS bool
	if n.conf.ForceImplicitTLS != nil {
		useImplicitTLS = *n.conf.ForceImplicitTLS
	} else {
		// Default logic: port 465 uses implicit TLS (backward compatibility)
		useImplicitTLS = n.conf.Smarthost.Port == "465"
	}

	if useImplicitTLS {
		tlsConfig, err := commoncfg.NewTLSConfig(n.conf.TLSConfig)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("parse TLS configuration: %w", err), notify.DefaultReason)
		}
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = n.conf.Smarthost.Host
		}

		conn, err = tls.Dial("tcp", n.conf.Smarthost.String(), tlsConfig)
		if err != nil {
			return notify.Retry(0, fmt.Errorf("establish TLS connection to server: %w", err), notify.DefaultReason)
		}
	} else {
		var (
			d   = net.Dialer{}
			err error
		)
		conn, err = d.DialContext(ctx, "tcp", n.conf.Smarthost.String())
		if err != nil {
			return notify.Retry(0, fmt.Errorf("establish connection to server: %w", err), notify.DefaultReason)
		}
	}
	c, err = smtp.NewClient(conn, n.conf.Smarthost.Host)
	if err != nil {
		conn.Close()
		return notify.Retry(0, fmt.Errorf("create SMTP client: %w", err), notify.DefaultReason)
	}
	defer func() {
		// Try to clean up after ourselves but don't log anything if something has failed.
		if err := c.Quit(); success && err != nil {
			n.logger.Warn("failed to close SMTP connection", "err", err)
		}
	}()

	if n.conf.Hello != "" {
		err = c.Hello(n.conf.Hello)
		if err != nil {
			return notify.Retry(0, fmt.Errorf("send EHLO command: %w", err), notify.DefaultReason)
		}
	}

	// Global Config guarantees RequireTLS is not nil.
	if *n.conf.RequireTLS && !useImplicitTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return notify.Retry(0, fmt.Errorf("'require_tls' is true (default) but %q does not advertise the STARTTLS extension", n.conf.Smarthost), notify.DefaultReason)
		}

		tlsConf, err := commoncfg.NewTLSConfig(n.conf.TLSConfig)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("parse TLS configuration: %w", err), notify.DefaultReason)
		}
		if tlsConf.ServerName == "" {
			tlsConf.ServerName = n.conf.Smarthost.Host
		}

		if err := c.StartTLS(tlsConf); err != nil {
			return notify.Retry(0, fmt.Errorf("send STARTTLS command: %w", err), notify.DefaultReason)
		}
	}

	if ok, mech := c.Extension("AUTH"); ok {
		auth, err := n.auth(ctx, mech)
		if err != nil {
			return notify.Retry(0, fmt.Errorf("find auth mechanism: %w", err), notify.DefaultReason)
		}
		if auth != nil {
			if err := c.Auth(auth); err != nil {
				return notify.Retry(0, fmt.Errorf("%T auth: %w", auth, err), notify.DefaultReason)
			}
		}
	}

	var (
		tmplErr error
		data    = notify.GetTemplateData(ctx, n.tmpl, as, n.logger)
		tmpl    = notify.TmplText(n.tmpl, data, &tmplErr)
	)
	from := tmpl(n.conf.From)
	if tmplErr != nil {
		return notify.Unrecoverable(fmt.Errorf("execute 'from' template: %w", tmplErr), notify.DefaultReason)
	}
	to := tmpl(n.conf.To)
	if tmplErr != nil {
		return notify.Unrecoverable(fmt.Errorf("execute 'to' template: %w", tmplErr), notify.DefaultReason)
	}

	addrs, err := mail.ParseAddressList(from)
	if err != nil {
		return notify.Unrecoverable(fmt.Errorf("parse 'from' addresses: %w", err), notify.DefaultReason)
	}
	if len(addrs) != 1 {
		return notify.Unrecoverable(fmt.Errorf("must be exactly one 'from' address (got: %d)", len(addrs)), notify.DefaultReason)
	}
	if err = c.Mail(addrs[0].Address); err != nil {
		return notify.Retry(0, fmt.Errorf("send MAIL command: %w", err), notify.DefaultReason)
	}
	addrs, err = mail.ParseAddressList(to)
	if err != nil {
		return notify.Unrecoverable(fmt.Errorf("parse 'to' addresses: %w", err), notify.DefaultReason)
	}
	for _, addr := range addrs {
		if err = c.Rcpt(addr.Address); err != nil {
			return notify.Retry(0, fmt.Errorf("send RCPT command: %w", err), notify.DefaultReason)
		}
	}

	// Send the email headers and body.
	message, err := c.Data()
	if err != nil {
		return notify.Retry(0, fmt.Errorf("send DATA command: %w", err), notify.DefaultReason)
	}
	closeOnce := sync.OnceValue(func() error {
		return message.Close()
	})
	// Close the message when this method exits in order to not leak resources. Even though we're calling this explicitly
	// further down, the method may exit before then.
	defer func() {
		// If we try close an already-closed writer, it'll send a subsequent request to the server which is invalid.
		_ = closeOnce()
	}()

	buffer := &bytes.Buffer{}
	for header, t := range n.conf.Headers {
		value, err := n.tmpl.ExecuteTextString(t, data)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("execute %q header template: %w", header, err), notify.DefaultReason)
		}
		fmt.Fprintf(buffer, "%s: %s\r\n", header, mime.QEncoding.Encode("utf-8", value))
	}

	if _, ok := n.conf.Headers["Message-Id"]; !ok {
		fmt.Fprintf(buffer, "Message-Id: %s\r\n", fmt.Sprintf("<%d.%d@%s>", time.Now().UnixNano(), rand.Uint64(), n.hostname))
	}

	if n.conf.Threading.Enabled {
		key, err := notify.ExtractGroupKey(ctx)
		if err != nil {
			return notify.Unrecoverable(err, notify.DefaultReason)
		}
		// Add threading headers. All notifications for the same alert group
		// (identified by key hash) are threaded together.
		threadBy := ""
		if n.conf.Threading.ThreadByDate != "none" {
			// ThreadByDate is 'daily':
			// Use current date so all mails for this alert today thread together.
			threadBy = time.Now().Format("2006-01-02")
		}
		keyHash := key.Hash()
		if len(keyHash) > 16 {
			keyHash = keyHash[:16]
		}
		// The thread root ID is a Message-ID that doesn't correspond to
		// any actual email. Email clients following the (commonly used) JWZ
		// algorithm will create a dummy container to group these messages.
		threadRootID := fmt.Sprintf("<alert-%s-%s@alertmanager>", keyHash, threadBy)
		fmt.Fprintf(buffer, "References: %s\r\n", threadRootID)
		fmt.Fprintf(buffer, "In-Reply-To: %s\r\n", threadRootID)
	}

	multipartBuffer := &bytes.Buffer{}
	multipartWriter := multipart.NewWriter(multipartBuffer)

	fmt.Fprintf(buffer, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(buffer, "Content-Type: multipart/alternative;  boundary=%s\r\n", multipartWriter.Boundary())
	fmt.Fprintf(buffer, "MIME-Version: 1.0\r\n\r\n")

	// TODO: Add some useful headers here, such as URL of the alertmanager
	// and active/resolved.
	_, err = message.Write(buffer.Bytes())
	if err != nil {
		return notify.Unrecoverable(fmt.Errorf("write headers: %w", err), notify.DefaultReason)
	}

	if len(n.conf.Text) > 0 {
		// Text template
		w, err := multipartWriter.CreatePart(textproto.MIMEHeader{
			"Content-Transfer-Encoding": {"quoted-printable"},
			"Content-Type":              {"text/plain; charset=UTF-8"},
		})
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("create part for text template: %w", err), notify.DefaultReason)
		}
		body, err := n.tmpl.ExecuteTextString(n.conf.Text, data)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("execute text template: %w", err), notify.DefaultReason)
		}
		qw := quotedprintable.NewWriter(w)
		_, err = qw.Write([]byte(body))
		if err != nil {
			return notify.Retry(0, fmt.Errorf("write text part: %w", err), notify.DefaultReason)
		}
		err = qw.Close()
		if err != nil {
			return notify.Retry(0, fmt.Errorf("close text part: %w", err), notify.DefaultReason)
		}
	}

	if len(n.conf.HTML) > 0 {
		// Html template
		// Preferred alternative placed last per section 5.1.4 of RFC 2046
		// https://www.ietf.org/rfc/rfc2046.txt
		w, err := multipartWriter.CreatePart(textproto.MIMEHeader{
			"Content-Transfer-Encoding": {"quoted-printable"},
			"Content-Type":              {"text/html; charset=UTF-8"},
		})
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("create part for html template: %w", err), notify.DefaultReason)
		}
		body, err := n.tmpl.ExecuteHTMLString(n.conf.HTML, data)
		if err != nil {
			return notify.Unrecoverable(fmt.Errorf("execute html template: %w", err), notify.DefaultReason)
		}
		qw := quotedprintable.NewWriter(w)
		_, err = qw.Write([]byte(body))
		if err != nil {
			return notify.Retry(0, fmt.Errorf("write HTML part: %w", err), notify.DefaultReason)
		}
		err = qw.Close()
		if err != nil {
			return notify.Retry(0, fmt.Errorf("close HTML part: %w", err), notify.DefaultReason)
		}
	}

	err = multipartWriter.Close()
	if err != nil {
		return notify.Unrecoverable(fmt.Errorf("close multipartWriter: %w", err), notify.DefaultReason)
	}

	_, err = message.Write(multipartBuffer.Bytes())
	if err != nil {
		return notify.Unrecoverable(fmt.Errorf("write body buffer: %w", err), notify.DefaultReason)
	}

	// Complete the message and await response.
	if err = closeOnce(); err != nil {
		return notify.Retry(0, fmt.Errorf("delivery failure: %w", err), notify.DefaultReason)
	}

	success = true
	return notify.Success()
}

type loginAuth struct {
	username, password string
}

func LoginAuth(username, password string) smtp.Auth {
	return &loginAuth{username, password}
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", []byte{}, nil
}

// Used for AUTH LOGIN. (Maybe password should be encrypted).
func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		switch strings.ToLower(string(fromServer)) {
		case "username:":
			return []byte(a.username), nil
		case "password:":
			return []byte(a.password), nil
		default:
			return nil, errors.New("unexpected server challenge")
		}
	}
	return nil, nil
}

type xoauth2Auth struct {
	username, token string
}

// newXOAuth2Auth returns an smtp.Auth implementing the XOAUTH2 SASL mechanism
// with the given user name and OAuth 2.0 access token.
func newXOAuth2Auth(username, token string) smtp.Auth {
	return &xoauth2Auth{username, token}
}

// Start refuses to send the bearer token over an unencrypted connection to a
// remote host, like smtp.PlainAuth does for passwords.
func (a *xoauth2Auth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !isLocalhost(server.Name) {
		return "", nil, errors.New("unencrypted connection")
	}
	return "XOAUTH2", []byte("user=" + a.username + "\x01auth=Bearer " + a.token + "\x01\x01"), nil
}

// Next answers the error challenge a server sends when it rejects the token.
// The mechanism requires an empty response, after which the server fails the
// authentication with its final status line.
func (a *xoauth2Auth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return []byte{}, nil
	}
	return nil, nil
}

func isLocalhost(name string) bool {
	return name == "localhost" || name == "127.0.0.1" || name == "::1"
}

// tokenCapture is an http.RoundTripper that never contacts a server. It
// records the Authorization header set by the OAuth 2.0 round tripper wrapped
// around it. The common package does not expose the token itself, so the token
// is read back from the "Bearer <token>" header that the round tripper sets
// after fetching or reusing a cached token.
type tokenCapture struct {
	authorization string
}

func (t *tokenCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	t.authorization = req.Header.Get("Authorization")
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// getAuthToken returns the access token for XOAUTH2, either the configured
// static token or one obtained (and cached until expiry) from the OAuth 2.0
// token endpoint.
func (n *Email) getAuthToken(ctx context.Context) (string, error) {
	if len(n.conf.AuthTokenFile) > 0 {
		content, err := os.ReadFile(n.conf.AuthTokenFile)
		if err != nil {
			return "", fmt.Errorf("could not read %s: %w", n.conf.AuthTokenFile, err)
		}
		return strings.TrimSpace(string(content)), nil
	}
	if len(n.conf.AuthToken) > 0 {
		return string(n.conf.AuthToken), nil
	}
	if n.conf.OAuth2 == nil {
		return "", errors.New("missing token for XOAUTH2 auth mechanism")
	}

	return n.fetchOAuth2Token(ctx)
}

// defaultOAuth2TokenTimeout bounds how long a notification waits for the token
// endpoint, including the time spent queued behind another request. It also
// bounds the token request itself, see oauth2DialContext. Each notifier keeps
// its own copy so that tests can shorten it without touching shared state.
const defaultOAuth2TokenTimeout = 30 * time.Second

// oauth2DialContext dials a fresh connection for the token request. The token
// source of the OAuth2 round tripper runs on a background context with an HTTP
// client that has no timeout, so a token endpoint that stalls would otherwise
// keep the request, and the semaphore slot held for it, forever. The dial and
// the connection are therefore bound by oauth2Timeout and are aborted when the
// context of the token request in flight ends. It is used together with
// WithKeepAlivesDisabled so every token request gets its own connection and
// with it its own deadline.
func (n *Email) oauth2DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	n.oauth2CtxMu.Lock()
	reqCtx := n.oauth2Ctx
	n.oauth2CtxMu.Unlock()
	dialCtx, cancel := context.WithTimeout(ctx, n.oauth2Timeout)
	defer cancel()
	if reqCtx != nil {
		stop := context.AfterFunc(reqCtx, cancel)
		defer stop()
	}

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, network, addr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(n.oauth2Timeout)); err != nil {
		conn.Close()
		return nil, err
	}
	if reqCtx != nil {
		// Unblock reads and writes when the token request is abandoned.
		context.AfterFunc(reqCtx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	}
	return conn, nil
}

// fetchOAuth2Token gets an access token from the cache or the token endpoint.
// The token source of the OAuth2 round tripper runs on its own context, so
// the fetch happens in a goroutine and the caller stops waiting as soon as its
// context ends or the timeout passes.
func (n *Email) fetchOAuth2Token(ctx context.Context) (string, error) {
	n.oauth2Once.Do(func() { n.oauth2Sem = make(chan struct{}, 1) })

	ctx, cancel := context.WithTimeout(ctx, n.oauth2Timeout)
	defer cancel()

	select {
	case n.oauth2Sem <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("wait for oauth2 token request: %w", ctx.Err())
	}

	type result struct {
		token string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-n.oauth2Sem }()
		token, err := n.requestOAuth2Token(ctx)
		done <- result{token, err}
	}()

	select {
	case r := <-done:
		return r.token, r.err
	case <-ctx.Done():
		return "", fmt.Errorf("fetch oauth2 token: %w", ctx.Err())
	}
}

// requestOAuth2Token must be called with oauth2Sem held.
func (n *Email) requestOAuth2Token(ctx context.Context) (string, error) {
	if n.oauth2RT == nil {
		var secret commoncfg.SecretReader = commoncfg.NewInlineSecret(string(n.conf.OAuth2.ClientSecret))
		if n.conf.OAuth2.ClientSecretFile != "" {
			secret = commoncfg.NewFileSecret(n.conf.OAuth2.ClientSecretFile)
		}
		n.oauth2Capture = &tokenCapture{}
		n.oauth2RT = commoncfg.NewOAuth2RoundTripper(secret, n.conf.OAuth2, n.oauth2Capture,
			commoncfg.WithKeepAlivesDisabled(),
			commoncfg.WithDialContextFunc(n.oauth2DialContext),
		)
	}

	n.oauth2CtxMu.Lock()
	n.oauth2Ctx = ctx
	n.oauth2CtxMu.Unlock()

	// The request is never sent. The round tripper adds the (cached or
	// freshly fetched) access token and hands it to the capturing transport.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.conf.OAuth2.TokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("oauth2 token request: %w", err)
	}
	if _, err := n.oauth2RT.RoundTrip(req); err != nil {
		return "", fmt.Errorf("fetch oauth2 token: %w", err)
	}
	_, token, ok := strings.Cut(n.oauth2Capture.authorization, " ")
	if !ok || token == "" {
		return "", errors.New("oauth2 token endpoint returned no access token")
	}
	return token, nil
}

func (n *Email) getPassword() (string, error) {
	if len(n.conf.AuthPasswordFile) > 0 {
		content, err := os.ReadFile(n.conf.AuthPasswordFile)
		if err != nil {
			return "", fmt.Errorf("could not read %s: %w", n.conf.AuthPasswordFile, err)
		}
		return strings.TrimSpace(string(content)), nil
	}
	return string(n.conf.AuthPassword), nil
}

func (n *Email) getAuthSecret() (string, error) {
	if len(n.conf.AuthSecretFile) > 0 {
		content, err := os.ReadFile(n.conf.AuthSecretFile)
		if err != nil {
			return "", fmt.Errorf("could not read %s: %w", n.conf.AuthSecretFile, err)
		}
		return string(content), nil
	}
	return string(n.conf.AuthSecret), nil
}
