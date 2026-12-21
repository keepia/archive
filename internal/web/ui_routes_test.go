package web

import (
	"bytes"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/web/ui"
)

// TestUIAssetsStayInTheirFolder sends the escaped spellings of ".." to
// /assets/ through the real route table, protect and authenticate (#242).
// The mux does not clean "%2e%2e", so only here can the request reach the UI
// handler undecoded, as a client that sends the path as it is (curl
// --path-as-is) makes it. Nothing outside the build's assets folder may be
// served, cached for a year. The embedded build holds at least dist/.keep
// (a UI build adds the root files), so the test needs neither a build nor a
// database.
func TestUIAssetsStayInTheirFolder(t *testing.T) {
	h := (&Server{allowedHosts: []string{"mail.example"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "https://mail.example"+path, nil))
		return rec
	}
	outside := append([]string{"/.keep"}, ui.RootPaths()...)
	for _, up := range []string{"../", "%2e%2e/", "%2E%2E/", ".%2e/", "%2e./", "..%2f", "%2e%2e%2f", "%2E%2E%2F"} {
		for _, name := range outside {
			path := "/assets/" + up + strings.TrimPrefix(name, "/")
			rec := get(path)
			// The mux redirects a plain ".." to the cleaned path, which is
			// no file under /assets/ either.
			if rec.Code == http.StatusOK || strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
				t.Errorf("%s: status %d, Cache-Control %q, body %q", path, rec.Code,
					rec.Header().Get("Cache-Control"), rec.Body.String())
			}
		}
	}
	// The build root is no listing under /assets/%2e%2e/ either.
	for _, path := range []string{"/assets/%2e%2e/", "/assets/%2E%2E/", "/assets/.%2e/"} {
		rec := get(path)
		if body := rec.Body.String(); strings.Contains(body, ".keep") || strings.Contains(body, "index.html") {
			t.Errorf("%s: served the build root: %d %q", path, rec.Code, body)
		}
	}
}

// TestUIAssetsAnswers sends the paths that are no asset file to /assets/
// through the real route table, protect and authenticate (#250). Each answers
// 404 and is not cached, immutable included; the UI's policies are on every
// answer, also those of the hint page or index at "/". The embedded build is
// whatever `make web` left (CI: only dist/.keep), so only headers are
// compared at "/", and the files themselves are tested in internal/web/ui.
func TestUIAssetsAnswers(t *testing.T) {
	h := (&Server{allowedHosts: []string{"mail.example"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "https://mail.example"+path, nil))
		return rec
	}
	// "/%61ssets/" is the folder under another spelling: the mux routes on
	// the decoded path, so it reaches the UI handler.
	for _, path := range []string{
		"/%61ssets/nope.js", "/assets/nope.js", "/assets/x/index.html", "/assets/%2e%2e/index.html",
		"/assets/", "/assets/sub/",
	} {
		rec := get(path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s: Cache-Control %q, want no-cache", path, got)
		}
		if rec.Header().Get("Location") != "" {
			t.Errorf("%s: redirects to %q", path, rec.Header().Get("Location"))
		}
		checkUIPolicies(t, path, rec)
	}
	// "/" is the index or, without a build, the hint page (status not pinned).
	rec := get("/")
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("/: Cache-Control %q", got)
	}
	checkUIPolicies(t, "/", rec)
	// The mux sends "/assets" to "/assets/" itself, never as immutable.
	rec = get("/assets")
	if rec.Code != http.StatusTemporaryRedirect || strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("/assets: status %d, Cache-Control %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

// checkUIPolicies checks the headers the UI handler puts on every answer.
func checkUIPolicies(t *testing.T, path string, rec *httptest.ResponseRecorder) {
	t.Helper()
	for name, want := range map[string]string{
		"Cross-Origin-Resource-Policy": "same-origin",
		"X-Frame-Options":              "DENY",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s: %s = %q, want %q", path, name, got, want)
		}
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Errorf("%s: Content-Security-Policy = %q", path, rec.Header().Get("Content-Security-Policy"))
	}
}

// TestDeviceAuthorizePageServedLikeRoot: the app's request to
// /device/authorize (#184, part 3), a navigation the system browser makes
// with the sign-in's parameters in the query, gets the page code exactly
// as "/" does: same status, headers (policies included) and body, and
// nothing of the query in the log. The page takes the query out of the
// address and sends it to the preview itself. Another method is refused:
// cross-site by protect's same-origin check, same-origin by the route
// table. Counter-proof: drop the route: the GET answers 404 and differs
// from "/".
func TestDeviceAuthorizePageServedLikeRoot(t *testing.T) {
	var logs bytes.Buffer
	h := (&Server{allowedHosts: []string{"mail.example"}, log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}).Handler()
	site := "none"
	serve := func(method, path, mode, dest string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://mail.example"+path, nil)
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set("Sec-Fetch-Mode", mode)
		req.Header.Set("Sec-Fetch-Dest", dest)
		if method != "GET" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	query := "?client_id=archivum-mac&redirect_uri=http%3A%2F%2F127.0.0.1%3A5000%2Fcallback&code_challenge=SECRET-challenge" +
		"&code_challenge_method=S256&scope=read%20sync&state=SECRET-state&device_name=Mac"
	root := serve("GET", "/", "navigate", "document")
	page := serve("GET", deviceAuthorizePath+query, "navigate", "document")
	if page.Code != root.Code || page.Body.String() != root.Body.String() {
		t.Fatalf("device page: %d %q, root: %d %q", page.Code, page.Body, root.Code, root.Body)
	}
	if got, want := page.Header(), root.Header(); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("device page headers %v, root %v", got, want)
	}
	checkUIPolicies(t, deviceAuthorizePath, page)
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		for s, want := range map[string]int{"cross-site": http.StatusForbidden, "same-origin": http.StatusMethodNotAllowed} {
			site = s
			if rec := serve(method, deviceAuthorizePath+query, "same-origin", "empty"); rec.Code != want {
				t.Errorf("%s %s from %s: %d, want %d", method, deviceAuthorizePath, s, rec.Code, want)
			}
		}
	}
	if strings.Contains(logs.String(), "SECRET-") {
		t.Fatalf("the log holds the query: %s", logs.String())
	}
}
