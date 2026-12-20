package notify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/config"
)

func TestSendTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	cfg, err := config.ParseWebhook(srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	w := NewWebhook(cfg)
	if w.client.Timeout != RequestTimeout {
		t.Fatalf("timeout %v", w.client.Timeout)
	}
	w.client.Timeout = 100 * time.Millisecond
	start := time.Now()
	_, err = w.Send(context.Background(), TestMessage(start))
	var de *DeliveryError
	if !errors.As(err, &de) || de.Status != 0 || de.Permanent() {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"120":                           2 * time.Minute,
		"-5":                            0,
		"soon":                          0,
		"Thu, 08 Oct 2026 12:10:00 GMT": 10 * time.Minute,
		"Thu, 08 Oct 2026 11:00:00 GMT": 0,
	} {
		if got := retryAfter(v, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("äöüß", 3); got != "äö…" {
		t.Fatal(got)
	}
	if got := truncate("abc", 3); got != "abc" {
		t.Fatal(got)
	}
}

// TestShortenCutsConstantsLast: when values cut to an ellipsis still do
// not fit, constant text is cut, the line break after the title and the
// closing line stay, and every span stays closed.
func TestShortenCutsConstantsLast(t *testing.T) {
	d := &draft{
		title:   []piece{constant("archivum: sync of "), value("work"), constant(" keeps failing")},
		entries: [][]piece{{constant("Account "), quoted("work"), constant(" (owner "), value("anna"), constant(", ID 3) failed.")}, {constant("x")}},
	}
	for _, limit := range []int{108, 80, 60} {
		got := d.fit(styleSlack, limit)
		if n := utf8.RuneCountInString(got); n > limit || strings.Count(got, "`")%2 != 0 ||
			!strings.Contains(got, "\n") || !strings.HasSuffix(got, "\n\n… and 1 more (see accounts)") {
			t.Errorf("limit %d: %q (%d runes)", limit, got, n)
		}
	}
	// 111 runes in full: the values are cut first, to the longest common
	// length that fits, and the constants stay.
	if got := d.fit(styleSlack, 108); !strings.Contains(got, "`wo…`") || !strings.Contains(got, "`an…`") || !strings.Contains(got, " keeps failing\nAccount `") ||
		!strings.Contains(got, ", ID 3) failed.") {
		t.Errorf("values are not cut before constants: %q", got)
	}
}

// TestSendHeaders (#585, part 6; #164): every format sends the message's ID
// under X-Archivum-Id and, with the same value, under X-Keepia-Archive-Id
// and X-Mail-Archive-Id, its old names until 2.0; the User-Agent keeps the
// tokens keepia-archive and mail-archive until 2.0.
func TestSendHeaders(t *testing.T) {
	for _, format := range []string{config.WebhookFormatJSON, config.WebhookFormatNtfy} {
		got := make(chan http.Header, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header.Clone() }))
		cfg, err := config.ParseWebhook(srv.URL, format, "")
		if err != nil {
			t.Fatal(err)
		}
		m := TestMessage(time.Unix(1700000000, 0))
		if _, err := NewWebhook(cfg).Send(context.Background(), m); err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		srv.Close()
		h := <-got
		for _, name := range []string{"X-Archivum-Id", "X-Keepia-Archive-Id", "X-Mail-Archive-Id"} {
			if h.Get(name) != "test-1700000000" {
				t.Errorf("%s: %s %q, want %q", format, name, h.Get(name), m.ID)
			}
		}
		if ua := h.Get("User-Agent"); ua != "archivum keepia-archive mail-archive" {
			t.Errorf("%s: User-Agent %q", format, ua)
		}
	}
}
