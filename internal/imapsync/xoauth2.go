package imapsync

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
)

// mechXOAUTH2 is the SASL mechanism of Google and Microsoft for OAuth2
// access tokens.
const mechXOAUTH2 = "XOAUTH2"

// ErrNoXOAUTH2 reports that the server does not announce AUTH=XOAUTH2, so
// an access token cannot be used. Nothing was sent: there is no fallback
// to LOGIN or PLAIN.
var ErrNoXOAUTH2 = errors.New("server does not offer XOAUTH2 (no AUTH=XOAUTH2 capability)")

// XOAUTH2Error reports that the server refused an access token.
type XOAUTH2Error struct {
	// Status and Scope come from the JSON challenge Google sends before
	// its NO, like "401" and "https://mail.google.com/". Both are empty
	// for a plain NO (Microsoft) or a challenge that is not JSON.
	Status string
	Scope  string
	// Err is the server's answer, without the token.
	Err error
}

func (e *XOAUTH2Error) Error() string {
	s := "XOAUTH2 refused"
	if e.Status != "" || e.Scope != "" {
		s += fmt.Sprintf(" (status %q, scope %q)", e.Status, e.Scope)
	}
	return s + ": " + e.Err.Error()
}

func (e *XOAUTH2Error) Unwrap() error { return e.Err }

// loginXOAUTH2 logs in with an access token. It sends AUTHENTICATE
// XOAUTH2 only if the server announces it, and nothing else.
func (conn *Conn) loginXOAUTH2(caps imap.CapSet, username, token string) error {
	if !caps.Has(imap.AuthCap(mechXOAUTH2)) {
		return &Error{Category: CategoryLogin, Op: opLogin, Err: ErrNoXOAUTH2}
	}
	cl, err := newXOAUTH2Client(username, token)
	if err != nil {
		return &Error{Category: CategoryLogin, Op: opLogin, Err: err}
	}
	conn.loginSent = true
	conn.m.begin("AUTHENTICATE", time.Time{}, 0)
	defer conn.m.end()
	if err := conn.c.Authenticate(cl); err != nil {
		return cl.refused(err)
	}
	return nil
}

// xoauth2Client is the client side of SASL XOAUTH2. go-sasl has none.
type xoauth2Client struct {
	ir []byte
	// secrets are the strings no error may contain: the token and the
	// initial response in base64.
	secrets []string
	// challenged, status and scope record the JSON challenge.
	challenged    bool
	status, scope string
}

func newXOAUTH2Client(username, token string) (*xoauth2Client, error) {
	// \x01 separates the fields; a control character would let one field
	// end early and add another.
	if strings.ContainsFunc(username, isControl) {
		return nil, errors.New("username contains a control character")
	}
	if strings.ContainsFunc(token, isControl) {
		return nil, errors.New("access token contains a control character")
	}
	ir := []byte("user=" + username + "\x01auth=Bearer " + token + "\x01\x01")
	return &xoauth2Client{
		ir:      ir,
		secrets: []string{token, base64.StdEncoding.EncodeToString(ir)},
	}, nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// Start returns the initial response "user=<u>\x01auth=Bearer <t>\x01\x01".
func (c *xoauth2Client) Start() (string, []byte, error) {
	return mechXOAUTH2, c.ir, nil
}

// Next answers the one challenge XOAUTH2 knows: on failure, Google sends a
// JSON object (status, schemes, scope) and waits for an empty response
// before its NO. go-imap writes the empty response as "=".
func (c *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	if c.challenged {
		return nil, errors.New("XOAUTH2: server sent a second challenge")
	}
	c.challenged = true
	var v struct {
		Status json.RawMessage `json:"status"`
		Scope  json.RawMessage `json:"scope"`
	}
	if json.Unmarshal(challenge, &v) == nil {
		c.status = c.clean(jsonText(v.Status))
		c.scope = c.clean(jsonText(v.Scope))
	}
	return []byte{}, nil
}

// jsonText returns a JSON string's value, or any other JSON value as it
// stands ("401" and 401 both give 401).
func jsonText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// maxChallengeField caps the status and scope taken from a challenge.
const maxChallengeField = 100

// clean makes a string from the server safe for an error: printable ASCII
// only, capped, without the secrets.
func (c *xoauth2Client) clean(s string) string {
	s = c.redact(s)
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
	if len(s) > maxChallengeField {
		s = s[:maxChallengeField] + "..."
	}
	return s
}

// redact replaces the secrets in s.
func (c *xoauth2Client) redact(s string) string {
	for _, secret := range c.secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[access token]")
		}
	}
	return s
}

func (c *xoauth2Client) leaks(s string) bool {
	for _, secret := range c.secrets {
		if secret != "" && strings.Contains(s, secret) {
			return true
		}
	}
	return false
}

// refused turns the error of AUTHENTICATE into one without the token: a
// server answer (NO, BAD) becomes an XOAUTH2Error with the challenge's
// status; any other error stays as it is unless it carries the token.
func (c *xoauth2Client) refused(err error) error {
	var ie *imap.Error
	if errors.As(err, &ie) {
		answer := *ie
		answer.Text = c.redact(answer.Text)
		return &XOAUTH2Error{Status: c.status, Scope: c.scope, Err: &answer}
	}
	if c.leaks(err.Error()) {
		err = &redactedError{msg: c.redact(err.Error())}
	}
	if c.challenged {
		return &XOAUTH2Error{Status: c.status, Scope: c.scope, Err: err}
	}
	return err
}

// redactedError is an error whose message had the token removed. It
// does not unwrap: the original still holds the token. Only text from
// the server can carry it, so the lost chain is a parse error at most.
type redactedError struct{ msg string }

func (e *redactedError) Error() string { return e.msg }
