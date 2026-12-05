package imaptest

import (
	"bufio"
	"encoding/base64"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/testwait"
)

// wire is a raw client connection to a test server.
type wire struct {
	t *testing.T
	c net.Conn
	r *bufio.Reader
}

func dialWire(t *testing.T, s *XOAUTH2Server) *wire {
	t.Helper()
	c, err := net.Dial("tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// A hang guard, never a delay: every read returns at once when the
	// server answers.
	if err := c.SetDeadline(time.Now().Add(testwait.Limit(t))); err != nil {
		t.Fatal(err)
	}
	w := &wire{t: t, c: c, r: bufio.NewReader(c)}
	w.read() // greeting
	return w
}

func (w *wire) send(line string) {
	w.t.Helper()
	if _, err := w.c.Write([]byte(line + "\r\n")); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wire) read() string {
	w.t.Helper()
	l, err := w.r.ReadString('\n')
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.TrimRight(l, "\r\n")
}

func ir(user, token string) string {
	return base64.StdEncoding.EncodeToString([]byte("user=" + user + "\x01auth=Bearer " + token + "\x01\x01"))
}

func wantSeen(t *testing.T, s *XOAUTH2Server, want ...Attempt) {
	t.Helper()
	got := s.Seen()
	if len(got) != len(want) {
		t.Fatalf("seen %d attempts, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			// Test tokens only; still, name the fields, not the values.
			t.Errorf("attempt %d: mechanism %s user %q ok=%v, want %s %q ok=%v (tokens equal: %v)", i,
				got[i].Mechanism, got[i].User, got[i].OK, want[i].Mechanism, want[i].User, want[i].OK, got[i].Token == want[i].Token)
		}
	}
}

func TestXOAUTH2Capabilities(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	w := dialWire(t, s)
	w.send("a CAPABILITY")
	caps := w.read()
	if !strings.Contains(caps, "AUTH=XOAUTH2") || strings.Contains(caps, "AUTH=PLAIN") || strings.Contains(caps, "LOGINDISABLED") {
		t.Errorf("capabilities: %s", caps)
	}
}

func TestXOAUTH2Grant(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	CreateMailboxes(t, s.User("a@example.com"), "INBOX")
	s.Grant("a@example.com", "tok-1")
	w := dialWire(t, s)
	w.send("a AUTHENTICATE XOAUTH2 " + ir("a@example.com", "tok-1"))
	if l := w.read(); !strings.HasPrefix(l, "a OK ") {
		t.Fatalf("got %q", l)
	}
	w.send("b EXAMINE INBOX")
	l := w.read()
	for strings.HasPrefix(l, "* ") {
		l = w.read()
	}
	if !strings.HasPrefix(l, "b OK ") {
		t.Fatalf("got %q", l)
	}
	wantSeen(t, s, Attempt{Mechanism: "XOAUTH2", User: "a@example.com", Token: "tok-1", OK: true})
}

// A client without SASL-IR gets an empty challenge for its response.
func TestXOAUTH2WithoutInitialResponse(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	s.Grant("a@example.com", "tok-1")
	w := dialWire(t, s)
	w.send("a AUTHENTICATE XOAUTH2")
	if l := w.read(); strings.TrimSpace(l) != "+" {
		t.Fatalf("got %q, want an empty challenge", l)
	}
	w.send(ir("a@example.com", "tok-1"))
	if l := w.read(); !strings.HasPrefix(l, "a OK ") {
		t.Fatalf("got %q", l)
	}
}

// Google's shape: the JSON challenge, an empty response, NO.
func TestXOAUTH2RefusedChallenge(t *testing.T) {
	for _, empty := range []string{"", "="} {
		s := StartXOAUTH2(t, "a@example.com")
		s.Grant("a@example.com", "tok-1")
		w := dialWire(t, s)
		w.send("a AUTHENTICATE XOAUTH2 " + ir("a@example.com", "tok-2"))
		l := w.read()
		ch, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(l, "+ "))
		if !strings.HasPrefix(l, "+ ") || err != nil || string(ch) != XOAUTH2Challenge {
			t.Fatalf("got %q (%s), want the JSON challenge", l, ch)
		}
		w.send(empty)
		if l := w.read(); l != "a NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)" {
			t.Fatalf("got %q", l)
		}
		wantSeen(t, s, Attempt{Mechanism: "XOAUTH2", User: "a@example.com", Token: "tok-2"})
	}
}

// Microsoft's shape: a plain NO.
func TestXOAUTH2RefusedPlainNO(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	s.PlainNO(true)
	w := dialWire(t, s)
	w.send("a AUTHENTICATE XOAUTH2 " + ir("a@example.com", "tok-1"))
	if l := w.read(); l != "a NO AUTHENTICATE failed." {
		t.Fatalf("got %q", l)
	}
}

func TestXOAUTH2Revoke(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	s.PlainNO(true)
	s.Grant("a@example.com", "tok-1")
	s.Revoke("tok-1")
	w := dialWire(t, s)
	w.send("a AUTHENTICATE XOAUTH2 " + ir("a@example.com", "tok-1"))
	if l := w.read(); !strings.HasPrefix(l, "a NO ") {
		t.Fatalf("got %q", l)
	}
}

// A token logs in only as the user it was granted to.
func TestXOAUTH2OtherUser(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com", "b@example.com")
	s.PlainNO(true)
	s.Grant("b@example.com", "tok-b")
	w := dialWire(t, s)
	w.send("a AUTHENTICATE XOAUTH2 " + ir("a@example.com", "tok-b"))
	if l := w.read(); !strings.HasPrefix(l, "a NO ") {
		t.Fatalf("got %q", l)
	}
}

func TestXOAUTH2Malformed(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	s.PlainNO(true)
	s.Grant("a@example.com", "tok-1")
	w := dialWire(t, s)
	// No trailing \x01\x01.
	w.send("a AUTHENTICATE XOAUTH2 " + base64.StdEncoding.EncodeToString([]byte("user=a@example.com\x01auth=Bearer tok-1")))
	if l := w.read(); !strings.HasPrefix(l, "a NO ") {
		t.Fatalf("got %q", l)
	}
	wantSeen(t, s, Attempt{Mechanism: "XOAUTH2"})
}

// Password logins never work, and other mechanisms are refused; Seen
// records both.
func TestXOAUTH2NoPassword(t *testing.T) {
	s := StartXOAUTH2(t, "a@example.com")
	w := dialWire(t, s)
	w.send(`a LOGIN "a@example.com" "pw"`)
	if l := w.read(); !strings.HasPrefix(l, "a NO ") {
		t.Fatalf("got %q", l)
	}
	w.send("b AUTHENTICATE PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00a@example.com\x00pw")))
	if l := w.read(); !strings.HasPrefix(l, "b NO ") {
		t.Fatalf("got %q", l)
	}
	wantSeen(t, s, Attempt{Mechanism: "LOGIN", User: "a@example.com"}, Attempt{Mechanism: "PLAIN"})
}
