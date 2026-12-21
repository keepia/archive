package web

import "net/http"

// apiVersion is the version of the JSON API this server speaks. It equals
// info.version of openapi.yaml (TestAPIVersionMatchesSpec). Within a version
// changes are additive only; anything else makes a new version, served
// under /api/v<N>/ next to the unprefixed version 1 (docs/reference/api.md,
// "API versions").
const apiVersion = "1"

// supportedAPIVersions lists every API version this server serves, oldest
// first. A previous version stays for at least 12 months after the first
// release that offers its successor.
var supportedAPIVersions = []string{apiVersion}

// apiVersionJSON is the answer of GET /api/version. It names no build or
// release version, so it tells nothing about the installed software.
type apiVersionJSON struct {
	Version   string   `json:"version"`
	Supported []string `json:"supported"`
}

// handleAPIVersion answers without a login, so that a client can check the
// server before it signs in. A server older than this endpoint answers 401
// there without a login (404 with one); a client reads any answer other than
// 200 with this body as "server too old".
func (s *Server) handleAPIVersion(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, apiVersionJSON{Version: apiVersion, Supported: supportedAPIVersions})
}
