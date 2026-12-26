package imapsync_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/testwait"
)

// markerToken is the access token of the tests; no error may contain it
// or the initial response that carries it.
const markerToken = "ya29.marker-token-5e1d"

const oauthUser = "alice@example.com"

// markerIR is the XOAUTH2 initial response for oauthUser and markerToken.
var markerIR = "user=" + oauthUser + "\x01auth=Bearer " + markerToken + "\x01\x01"

// noToken fails if err's text, in any form, contains the marker token or
// the initial response in base64.
func noToken(t *testing.T, err error) {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString([]byte(markerIR))
	for _, s := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		if strings.Contains(s, markerToken) || strings.Contains(s, b64) {
			t.Fatal("the error contains the access token") // never print it
		}
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), markerToken) {
			t.Fatal("an error in the chain contains the access token")
		}
	}
}

func oauthConfig(host string, port int) imapsync.Config {
	return imapsync.Config{
		Host: host, Port: port, TLSMode: imapsync.TLSModeNone,
		Username: oauthUser, Password: "pw", AccessToken: markerToken,
		AllowedNetworks: imaptest.Loopback,
	}
}

func dialCtx(t *testing.T, cfg imapsync.Config) (*imapsync.Conn, error) {
	t.Helper()
	// The context also bounds the connection's life: a hang guard.
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(t))
	t.Cleanup(cancel)
	return imapsync.Dial(ctx, cfg)
}

// wantNoPassword fails if the server saw anything but XOAUTH2 attempts.
func wantNoPassword(t *testing.T, s *imaptest.XOAUTH2Server) {
	t.Helper()
	for _, a := range s.Seen() {
		if a.Mechanism != "XOAUTH2" {
			t.Errorf("the client tried %s after XOAUTH2", a.Mechanism)
		}
	}
}

func TestXOAUTH2Login(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser)
	u := s.User(oauthUser)
	imaptest.CreateMailboxes(t, u, "INBOX", "Archive")
	imaptest.Append(t, u, "INBOX", []byte("Subject: hi\r\n\r\nbody\r\n"))
	s.Grant(oauthUser, markerToken)

	cfg := oauthConfig(s.Host, s.Port)
	cfg.Password = "" // an OAuth account has none
	conn, err := dialCtx(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	folders, err := conn.ListFolders()
	if err != nil || len(folders) != 2 {
		t.Fatalf("folders = %v, %v", folders, err)
	}
	if _, err := conn.Examine("INBOX"); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	err = imapsync.FetchAfter(conn, 0, func(r io.Reader) (string, error) {
		b, err := io.ReadAll(r)
		return string(b), err
	}, func(m imapsync.Message[string]) error {
		bodies = append(bodies, m.Body)
		return nil
	})
	if err != nil || len(bodies) != 1 || !strings.Contains(bodies[0], "body") {
		t.Fatalf("bodies = %q, %v", bodies, err)
	}
	seen := s.Seen()
	if len(seen) != 1 || seen[0].Mechanism != "XOAUTH2" || seen[0].User != oauthUser || !seen[0].OK {
		t.Fatalf("seen = %d attempts, want one successful XOAUTH2 login as %s", len(seen), oauthUser)
	}
	if seen[0].Token != markerToken {
		t.Error("the server saw another token") // never print it
	}
}

// Google: a JSON challenge, an empty response, then NO. The password is
// right for nothing, and LOGIN is never tried.
func TestXOAUTH2RefusedGoogle(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser)
	imaptest.CreateMailboxes(t, s.User(oauthUser), "INBOX")
	s.Grant(oauthUser, "another-token")
	_, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
	var xe *imapsync.XOAUTH2Error
	if !errors.As(err, &xe) || xe.Status != "401" || xe.Scope != "https://mail.google.com/" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), `status "401"`) || !strings.Contains(err.Error(), "Invalid credentials") {
		t.Errorf("err = %v", err)
	}
	if seen := s.Seen(); len(seen) != 1 || seen[0].OK {
		t.Errorf("seen = %d attempts", len(seen))
	}
	wantNoPassword(t, s)
}

// Microsoft: a plain NO without a challenge.
func TestXOAUTH2RefusedMicrosoft(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser)
	s.PlainNO(true)
	_, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
	var xe *imapsync.XOAUTH2Error
	if !errors.As(err, &xe) || xe.Status != "" || xe.Scope != "" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "AUTHENTICATE failed.") {
		t.Errorf("err = %v", err)
	}
	wantNoPassword(t, s)
}

// A token that worked is refused once revoked.
func TestXOAUTH2Revoked(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser)
	imaptest.CreateMailboxes(t, s.User(oauthUser), "INBOX")
	s.Grant(oauthUser, markerToken)
	conn, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	s.Revoke(markerToken)
	_, err = dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
	wantNoPassword(t, s)
}

// A token granted to another user does not log in as this one.
func TestXOAUTH2WrongUser(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser, "bob@example.com")
	s.Grant("bob@example.com", markerToken)
	_, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
}

// A server without AUTH=XOAUTH2 gets nothing, not even LOGIN with the
// password that would work there.
func TestXOAUTH2NotOffered(t *testing.T) {
	u := imapmemserver.NewUser("u", "pw")
	imaptest.CreateMailboxes(t, u, "INBOX")
	host, port := imaptest.Start(t, u)
	cfg := oauthConfig(host, port)
	cfg.Username, cfg.Password = "u", "pw" // LOGIN would succeed
	_, err := dialCtx(t, cfg)
	wantCategory(t, err, imapsync.CategoryLogin, false)
	noToken(t, err)
	if !errors.Is(err, imapsync.ErrNoXOAUTH2) {
		t.Fatalf("err = %v", err)
	}
}

// The wire, line by line: the initial response, Google's challenge with a
// server that echoes the token, the empty response, the NO.
func TestXOAUTH2Wire(t *testing.T) {
	echo := base64.StdEncoding.EncodeToString([]byte(`{"status":"401 ` + markerToken + `","scope":"https://mail.google.com/"}`))
	got := make(chan []string, 1)
	s := imaptest.StartScript(t, func(c *imaptest.ScriptConn) error {
		if err := c.Send("* OK [CAPABILITY IMAP4rev1 SASL-IR AUTH=XOAUTH2 AUTH=PLAIN] ready"); err != nil {
			return err
		}
		tag, line, err := c.Next()
		if err != nil {
			return err
		}
		if err := c.Send("+ " + echo); err != nil {
			return err
		}
		first, rest, err := c.Next()
		if err != nil {
			got <- []string{line, "no response: " + err.Error()}
			return err
		}
		got <- []string{line, strings.TrimSpace(first + " " + rest)}
		return c.Send(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials " + markerToken)
	})
	_, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
	if !strings.Contains(err.Error(), "[access token]") {
		t.Errorf("err = %v", err)
	}
	var lines []string
	select {
	case lines = <-got:
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the server saw no AUTHENTICATE")
	}
	want := "AUTHENTICATE XOAUTH2 " + base64.StdEncoding.EncodeToString([]byte(markerIR))
	if lines[0] != want {
		t.Error("the initial response differs") // never print it
	}
	// The empty response: go-imap writes "=", Google documents an empty
	// line; the fake server takes both.
	if lines[1] != "=" && lines[1] != "" {
		t.Errorf("response to the challenge = %q, want empty", lines[1])
	}
	if err := s.Wait(t); err != nil {
		t.Fatal(err)
	}
}

// Microsoft's NO with the token echoed in its text.
func TestXOAUTH2PlainNOEcho(t *testing.T) {
	s := imaptest.StartScript(t, func(c *imaptest.ScriptConn) error {
		if err := c.Send("* OK [CAPABILITY IMAP4rev1 SASL-IR AUTH=XOAUTH2] ready"); err != nil {
			return err
		}
		tag, err := c.Expect("AUTHENTICATE XOAUTH2 ")
		if err != nil {
			return err
		}
		return c.Send(tag + " NO AUTHENTICATE failed. " + base64.StdEncoding.EncodeToString([]byte(markerIR)))
	})
	_, err := dialCtx(t, oauthConfig(s.Host, s.Port))
	wantCategory(t, err, imapsync.CategoryLogin, true)
	noToken(t, err)
	if err := s.Wait(t); err != nil {
		t.Fatal(err)
	}
}

// A user name with \x01 could end the field early: nothing is sent.
func TestXOAUTH2ControlCharacter(t *testing.T) {
	s := imaptest.StartXOAUTH2(t, oauthUser)
	cfg := oauthConfig(s.Host, s.Port)
	cfg.Username = oauthUser + "\x01auth=Bearer x"
	_, err := dialCtx(t, cfg)
	wantCategory(t, err, imapsync.CategoryLogin, false)
	noToken(t, err)
	if seen := s.Seen(); len(seen) != 0 {
		t.Errorf("seen = %d attempts", len(seen))
	}
}
