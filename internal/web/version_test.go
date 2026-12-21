package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
)

// TestAPIVersionMatchesSpec ties the API version the server answers to
// info.version of openapi.yaml, and its answer to the APIVersion schema.
func TestAPIVersionMatchesSpec(t *testing.T) {
	spec := servedSpec(t)
	info, _ := spec["info"].(map[string]any)
	if v, _ := info["version"].(string); v != apiVersion {
		t.Errorf("info.version is %q, the server answers %q", v, apiVersion)
	}
	// The current version is served, and it is the newest one.
	if len(supportedAPIVersions) == 0 || supportedAPIVersions[len(supportedAPIVersions)-1] != apiVersion {
		t.Errorf("supported versions %q do not end with %q", supportedAPIVersions, apiVersion)
	}
	schemas, _ := spec["components"].(map[string]any)["schemas"].(map[string]any)
	s, ok := schemas["APIVersion"].(map[string]any)
	if !ok {
		t.Fatal("no schema APIVersion")
	}
	for _, p := range compareSchema(reflect.TypeFor[apiVersionJSON](), s, true) {
		t.Errorf("APIVersion: %s", p)
	}
}

// TestServeAPIVersion sends raw requests through the real route table
// without a database: GET /api/version answers without a login, also when
// the request carries an invalid key or a cookie, which it never reads.
func TestServeAPIVersion(t *testing.T) {
	h := New(nil, nil, slog.New(slog.DiscardHandler), Options{}).Handler()
	for _, c := range []struct {
		name   string
		header map[string]string
	}{
		{"no login", nil},
		{"invalid key", map[string]string{"Authorization": "Bearer ma_invalid"}},
		{"unknown cookie", map[string]string{"Cookie": "session=unknown"}},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
		req.Host = "localhost"
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		resp := rec.Result()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("%s: Content-Type %q", c.name, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control %q", c.name, cc)
		}
		if got, want := string(body), `{"version":"1","supported":["1"]}`+"\n"; got != want {
			t.Errorf("%s: body %q, want %q", c.name, got, want)
		}
		var v apiVersionJSON
		if err := json.Unmarshal(body, &v); err != nil {
			t.Fatal(err)
		}
		if v.Version != apiVersion || !slices.Equal(v.Supported, supportedAPIVersions) {
			t.Errorf("%s: %+v", c.name, v)
		}
	}

	// Only GET is public: another method needs a login like any unknown
	// method under /api/.
	req := httptest.NewRequest(http.MethodPost, "/api/version", nil)
	req.Host = "localhost"
	req.Header.Set("Origin", "http://localhost")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/version: %d, want 401", rec.Code)
	}
}
