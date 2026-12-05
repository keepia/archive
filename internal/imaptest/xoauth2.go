package imaptest

import (
	"bytes"
	"crypto/rand"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
)

// XOAUTH2Server is a test server that logs in only with SASL XOAUTH2 and
// the access tokens granted to its users. It announces AUTH=XOAUTH2 and no
// other mechanism, and its password LOGIN always fails, so a client that
// falls back to a password cannot get in.
//
// A refused token is answered as Google documents it: a continuation
// request with a base64 JSON object (status, schemes, scope), then, after
// the client's empty response, "NO [AUTHENTICATIONFAILED] Invalid
// credentials (Failure)". In the plain-NO mode it is answered as Microsoft
// does: "NO AUTHENTICATE failed." without a challenge.
type XOAUTH2Server struct {
	Host string
	Port int

	mu      sync.Mutex
	users   map[string]*imapmemserver.User
	tokens  map[string]string // token -> user name
	plainNO bool
	seen    []Attempt
	// roles, if set, is what LIST answers (see Roles).
	roles map[string]imap.MailboxAttr
}

// Roles makes LIST answer exactly these mailboxes with these attributes
// (StartWithRoles), so a test sees trash and spam folders; nil ends it.
func (s *XOAUTH2Server) Roles(mailboxes map[string]imap.MailboxAttr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles = mailboxes
}

// Attempt is one login attempt the XOAUTH2Server saw.
type Attempt struct {
	// Mechanism is "XOAUTH2", "LOGIN" for a password login, or the SASL
	// mechanism another AUTHENTICATE asked for.
	Mechanism string
	// User is the user name the client sent; "" if the XOAUTH2 initial
	// response was malformed.
	User string
	// Token is the bearer token of an XOAUTH2 attempt. Tests compare it;
	// they never print it.
	Token string
	// OK reports whether the attempt logged in.
	OK bool
}

// XOAUTH2Challenge is the JSON object the server sends, as Google does,
// before it refuses a token.
const XOAUTH2Challenge = `{"status":"401","schemes":"bearer","scope":"https://mail.google.com/"}`

// StartXOAUTH2 serves a mailbox for each user name on a random local port
// until the test ends. Connect without TLS. No token is granted yet.
func StartXOAUTH2(t testing.TB, users ...string) *XOAUTH2Server {
	t.Helper()
	s := newXOAUTH2(users)
	s.Host, s.Port = serve(t, func(*imapmemserver.Server) imapserver.Session {
		return &xoauth2Session{srv: s}
	})
	return s
}

// ServeXOAUTH2 is StartXOAUTH2 outside a test, for tools/demo: it serves
// on ln until stop is called. Host and Port are those of ln. The server
// never imports this package.
func ServeXOAUTH2(ln net.Listener, users ...string) (s *XOAUTH2Server, stop func()) {
	s = newXOAUTH2(users)
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &xoauth2Session{srv: s}, nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
		Logger:       discard{},
	})
	go func() { _ = srv.Serve(ln) }()
	addr := ln.Addr().(*net.TCPAddr)
	s.Host, s.Port = addr.IP.String(), addr.Port
	return s, func() { _ = srv.Close() }
}

// newXOAUTH2 returns the server's state with a mailbox for each user name.
func newXOAUTH2(users []string) *XOAUTH2Server {
	s := &XOAUTH2Server{users: map[string]*imapmemserver.User{}, tokens: map[string]string{}}
	for _, name := range users {
		// The password is random and unused: Login always fails.
		s.users[name] = imapmemserver.NewUser(name, rand.Text())
	}
	return s
}

// User returns the mailbox of a user name given to StartXOAUTH2, to fill
// with CreateMailboxes and Append.
func (s *XOAUTH2Server) User(name string) *imapmemserver.User {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.users[name]
}

// Grant makes token log in as user from now on.
func (s *XOAUTH2Server) Grant(user, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = user
}

// Revoke withdraws a granted token: logins with it fail from now on.
func (s *XOAUTH2Server) Revoke(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, token)
}

// PlainNO switches between Google's answer to a refused token (a JSON
// challenge, then NO; the default) and Microsoft's (a plain NO).
func (s *XOAUTH2Server) PlainNO(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plainNO = on
}

// Seen returns the login attempts so far, oldest first.
func (s *XOAUTH2Server) Seen() []Attempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func (s *XOAUTH2Server) record(a Attempt) {
	s.mu.Lock()
	s.seen = append(s.seen, a)
	s.mu.Unlock()
}

// check returns the user's mailbox if token is granted to user, and
// whether the server answers in the plain-NO mode.
func (s *XOAUTH2Server) check(user, token string) (*imapmemserver.User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if granted, ok := s.tokens[token]; ok && granted == user {
		return s.users[user], s.plainNO
	}
	return nil, s.plainNO
}

// xoauth2Session is a session that authenticates only with XOAUTH2. Its
// UserSession is nil until then.
type xoauth2Session struct {
	*imapmemserver.UserSession
	srv *XOAUTH2Server
}

var _ imapserver.SessionSASL = (*xoauth2Session)(nil)

func (s *xoauth2Session) Login(username, _ string) error {
	s.srv.record(Attempt{Mechanism: "LOGIN", User: username})
	return imapserver.ErrAuthFailed
}

// List answers with the server's roles if set, else the mailbox's folders.
func (s *xoauth2Session) List(w *imapserver.ListWriter, ref string, patterns []string, opts *imap.ListOptions) error {
	s.srv.mu.Lock()
	roles := s.srv.roles
	s.srv.mu.Unlock()
	if roles != nil {
		return (&rolesSession{roles: roles, delim: '/'}).List(w, ref, patterns, opts)
	}
	return s.UserSession.List(w, ref, patterns, opts)
}

func (s *xoauth2Session) AuthenticateMechanisms() []string {
	return []string{"XOAUTH2"}
}

func (s *xoauth2Session) Authenticate(mech string) (sasl.Server, error) {
	if mech != "XOAUTH2" {
		s.srv.record(Attempt{Mechanism: mech})
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "SASL mechanism not supported"}
	}
	return &xoauth2ServerSASL{sess: s}, nil
}

// xoauth2ServerSASL is the server side of one AUTHENTICATE XOAUTH2.
type xoauth2ServerSASL struct {
	sess *xoauth2Session
	// asked: the server sent an empty challenge for the initial response
	// (a client without SASL-IR). refused: it sent the JSON challenge.
	asked, refused bool
}

func (x *xoauth2ServerSASL) Next(response []byte) (challenge []byte, done bool, err error) {
	switch {
	case x.refused:
		// Google waits for an empty response, then says NO.
		if len(response) != 0 {
			return nil, false, &imap.Error{Type: imap.StatusResponseTypeBad, Text: "expected an empty response"}
		}
		return nil, false, &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeAuthenticationFailed,
			Text: "Invalid credentials (Failure)",
		}
	case response == nil && !x.asked:
		x.asked = true
		return nil, false, nil
	}
	user, token, ok := parseXOAUTH2(response)
	u, plainNO := x.sess.srv.check(user, token)
	if !ok {
		user, token = "", ""
	}
	x.sess.srv.record(Attempt{Mechanism: "XOAUTH2", User: user, Token: token, OK: ok && u != nil})
	if ok && u != nil {
		x.sess.UserSession = imapmemserver.NewUserSession(u)
		return nil, true, nil
	}
	if plainNO {
		return nil, false, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "AUTHENTICATE failed."}
	}
	x.refused = true
	return []byte(XOAUTH2Challenge), false, nil
}

// parseXOAUTH2 parses "user=<u>\x01auth=Bearer <t>\x01\x01".
func parseXOAUTH2(b []byte) (user, token string, ok bool) {
	rest, found := bytes.CutSuffix(b, []byte("\x01\x01"))
	if !found {
		return "", "", false
	}
	userField, authField, found := bytes.Cut(rest, []byte("\x01"))
	if !found {
		return "", "", false
	}
	u, okUser := strings.CutPrefix(string(userField), "user=")
	tok, okAuth := strings.CutPrefix(string(authField), "auth=Bearer ")
	if !okUser || !okAuth || u == "" || tok == "" || strings.Contains(tok, "\x01") {
		return "", "", false
	}
	return u, tok, true
}
