package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// wantHeaders checks the exact values of single headers.
func wantHeaders(t *testing.T, name string, h http.Header, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got := h.Values(k); !slices.Equal(got, []string{v}) {
			t.Errorf("%s: %s %q, want %q", name, k, got, v)
		}
	}
}

// TestDownloadHeaders: a message file and its parts are kept by no cache
// and embedded by no other site. Counter-proofs: drop either header from
// handleMessageRaw or handleMessagePart.
func TestDownloadHeaders(t *testing.T) {
	f := newAPIFixture(t)
	for _, path := range []string{"/raw", "/parts/1"} {
		resp := f.get("/api/messages/" + f.ids["rich"] + path)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		wantHeaders(t, path, resp.Header, map[string]string{
			"Cache-Control": "no-store", "Cross-Origin-Resource-Policy": "same-origin",
			"Content-Security-Policy": "default-src 'none'; sandbox", "X-Content-Type-Options": "nosniff",
		})
	}
}

// TestHTMLHeaders: the mail frame's document is embedded by no other site.
// Counter-proof: drop the header from handleMessageHTML.
func TestHTMLHeaders(t *testing.T) {
	f := newAPIFixture(t)
	resp := f.get("/api/messages/" + f.ids["rich"] + "/html")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	wantHeaders(t, "html", resp.Header, map[string]string{
		"Cache-Control": "no-store", "Cross-Origin-Resource-Policy": "same-origin", "X-Frame-Options": "SAMEORIGIN",
	})
}

// TestMetricsHeaders: the metrics are embedded by no other site.
// Counter-proof: drop the header from handleMetrics.
func TestMetricsHeaders(t *testing.T) {
	f := newAuthFixture(t)
	f.addUser("admin", keyPassword, true)
	f.loginOK("admin", keyPassword)
	status, _, h := f.metricsGet("")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	wantHeaders(t, "metrics", h, map[string]string{"Cache-Control": "no-store", "Cross-Origin-Resource-Policy": "same-origin"})
}

// TestAuditActionLimit: the log takes 100 different actions in one request.
// Counter-proofs: drop the limit; count the values before auditValues.
func TestAuditActionLimit(t *testing.T) {
	f := newAPIFixture(t)
	query := func(n int, more ...string) string {
		q := url.Values{"action": more}
		for i := range n {
			q.Add("action", "aa.z"+strings.Repeat("z", i))
		}
		return q.Encode()
	}
	for name, c := range map[string]struct {
		query string
		want  int
	}{
		"100":              {query(100), http.StatusOK},
		"101":              {query(101), http.StatusBadRequest},
		"100 and repeated": {query(100, "aa.z", "aa.zz", "aa.z"), http.StatusOK},
	} {
		resp := f.get("/api/audit?" + c.query)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != c.want || (c.want == http.StatusBadRequest) != strings.Contains(string(body), "at most 100 action values") {
			t.Errorf("%s values: %d %s", name, resp.StatusCode, body)
		}
	}
}

// TestOriginScheme: when the browser is known to have come over HTTPS, the
// same host over plain HTTP is another origin; otherwise the scheme is not
// compared, so that a proxy that is not listed keeps working.
// Counter-proofs: drop the scheme from sameOrigin; compare it always.
func TestOriginScheme(t *testing.T) {
	proxy := netip.MustParsePrefix("192.0.2.1/32")
	s, _ := hardeningServer(t, io.Discard, proxy)
	h := s.Handler()
	for _, c := range []struct {
		name, remote, proto string
		tls                 bool
		origin              string
		want                int
	}{
		{"http page, TLS", "198.51.100.7:1", "", true, "http://mail.example", http.StatusForbidden},
		{"HTTP page, TLS", "198.51.100.7:1", "", true, "HTTP://mail.example", http.StatusForbidden},
		{"http page, trusted proxy with TLS", "192.0.2.1:1", "https", false, "http://mail.example", http.StatusForbidden},
		{"http page, proxy on this host with TLS", "127.0.0.1:1", "https", false, "http://mail.example", http.StatusForbidden},
		{"https page, TLS", "198.51.100.7:1", "", true, "https://mail.example", http.StatusOK},
		{"https page, trusted proxy with TLS", "192.0.2.1:1", "https", false, "https://mail.example", http.StatusOK},
		{"http page, plain HTTP", "198.51.100.7:1", "", false, "http://mail.example", http.StatusOK},
		{"http page, unlisted proxy", "198.51.100.7:1", "https", false, "http://mail.example", http.StatusOK},
		{"https page, unlisted proxy", "198.51.100.7:1", "", false, "https://mail.example", http.StatusOK},
	} {
		req := hardeningRequest("POST", "/api/session", aliceLogin, c.remote, c.proto, c.tls)
		req.Header.Set("Origin", c.origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
}
