package smtpd

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/testwait"
)

func htmlMail(subject string) string {
	return strings.Replace(message(subject), "\r\n\r\nHello.", "\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>wartezimmer</p>", 1)
}

// stored waits until n messages are files: their deliveries then only have
// the text and the database left. Nobody signals this, so it polls.
func (f *fixture) stored(n int) {
	f.t.Helper()
	for end := time.Now().Add(testwait.Limit(f.t)); ; time.Sleep(5 * time.Millisecond) {
		files := 0
		_ = filepath.WalkDir(filepath.Join(f.srv.Blobs.Root(), "messages"), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				files++
			}
			return nil
		})
		if files >= n {
			return
		}
		if time.Now().After(end) {
			f.t.Fatalf("%d of %d messages are files", files, n)
		}
	}
}

// TestReceiveWaitsForConversion: deliveries that wait for their turn to
// convert an HTML body (mime.HTMLToText), here for longer than the server's
// time limits for reading and writing, are answered 250 and stored. A client
// that has gone meanwhile loses nothing either: its message is stored, and
// sending it again is accepted and adds no second copy.
//
// Counter-proofs: HTMLToText without its limit: a delivery is answered while
// the places are taken; an answer 554, or no save, in Data once a delivery
// has waited longer than WriteTimeout.
func TestReceiveWaitsForConversion(t *testing.T) {
	const limit = time.Second
	f := newFixture(t, func(s *Server) { s.ReadTimeout, s.WriteTimeout = limit, limit })
	rcpts := []string{"archive@archive.test"}
	release := mime.HoldConversions()
	held := true
	defer func() {
		if held {
			release()
		}
	}()

	subjects := []string{"wombat", "quoll", "dingo", "bilby"}
	answers := make(chan error, len(subjects))
	for _, s := range subjects {
		go func() { answers <- f.send("sender@example.com", rcpts, htmlMail(s)) }()
	}
	gone := f.dial()
	if err := gone.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := gone.Rcpt(rcpts[0], nil); err != nil {
		t.Fatal(err)
	}
	w, err := gone.Data()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(htmlMail("numbat"))); err != nil {
		t.Fatal(err)
	}
	go func() { _ = w.Close() }() // waits for an answer that never comes
	f.stored(len(subjects) + 1)
	_ = gone.Close()

	// The point is to exceed the limits, so this is a wait for time.
	select {
	case err := <-answers:
		t.Fatalf("answered while the places are taken: %v", err)
	case <-time.After(limit + limit/2):
	}
	release()
	held = false
	for range subjects {
		if err := <-answers; err != nil {
			t.Errorf("a delivery that waited: %v", err)
		}
	}
	if err := f.send("sender@example.com", rcpts, htmlMail("numbat")); err != nil {
		t.Errorf("sent again: %v", err)
	}
	f.srv.inflight.Wait() // the first delivery of "numbat"
	for _, s := range append(subjects, "numbat") {
		if got := f.rows(s); len(got) != 1 || got[0] != "journal: 11" {
			t.Errorf("%s: rows %q", s, got)
		}
		if got := f.envelopes(s); len(got) != 1 {
			t.Errorf("%s: envelopes %v", s, got)
		}
	}
}
