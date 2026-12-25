package web

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	uipkg "github.com/pklnx/archivum/internal/web/ui"
)

// specMethods are the operations of a path item that can match a route.
var specMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

// expectedSecurity is the security an operation must declare for a route's
// access: read and sync routes name the API key and device scope they
// need; metrics is never a device scope, the offline copy takes a device
// alone, and tags and notes take no session.
func expectedSecurity(a access) any {
	session := map[string]any{"session": []any{}}
	switch a {
	case accessPublic, accessLogin, accessDeviceClient:
		return []any{}
	case accessRead, accessSync:
		return []any{session, map[string]any{"apiKey": []any{requiredScope(a)}}, map[string]any{"deviceToken": []any{requiredScope(a)}}}
	case accessAnnotate:
		return []any{map[string]any{"apiKey": []any{requiredScope(a)}}, map[string]any{"deviceToken": []any{requiredScope(a)}}}
	case accessOffline:
		return []any{map[string]any{"deviceToken": []any{requiredScope(a)}}}
	case accessMetrics:
		return []any{session, map[string]any{"apiKey": []any{requiredScope(a)}}}
	default:
		return []any{session}
	}
}

// compareSpec lists the differences between the route table and an OpenAPI
// document decoded from JSON.
func compareSpec(routes []route, spec map[string]any) []string {
	var problems []string
	paths, _ := spec["paths"].(map[string]any)
	inTable := make(map[string]bool)
	opIDs := make(map[string]string)
	for _, rt := range routes {
		if rt.ui || rt.catchAll {
			continue
		}
		method, path, _ := strings.Cut(rt.pattern, " ")
		inTable[strings.ToLower(method)+" "+path] = true
		item, _ := paths[path].(map[string]any)
		op, ok := item[strings.ToLower(method)].(map[string]any)
		if !ok {
			problems = append(problems, "no operation in openapi.yaml for "+rt.pattern)
			continue
		}
		sec, ok := op["security"]
		if !ok {
			sec = spec["security"]
		}
		if want := expectedSecurity(rt.access); !reflect.DeepEqual(sec, want) {
			problems = append(problems, fmt.Sprintf("%s: security is %v, want %v", rt.pattern, sec, want))
		}
		// x-auditor (#393) marks exactly the auditor allowlist; public
		// routes need no login, so it says nothing there.
		if rt.access != accessPublic {
			if x, _ := op["x-auditor"].(bool); x != rt.auditor {
				problems = append(problems, fmt.Sprintf("%s: x-auditor is %v, want %v", rt.pattern, x, rt.auditor))
			}
		} else if _, ok := op["x-auditor"]; ok {
			problems = append(problems, rt.pattern+": x-auditor on a public route")
		}
		declared := make(map[string]bool)
		for _, list := range []any{item["parameters"], op["parameters"]} {
			params, _ := list.([]any)
			for _, p := range params {
				if pm := resolveParam(spec, p); pm["in"] == "path" {
					name, _ := pm["name"].(string)
					declared[name] = true
				}
			}
		}
		for _, m := range pathParam.FindAllStringSubmatch(path, -1) {
			if !declared[m[1]] {
				problems = append(problems, fmt.Sprintf("%s: no path parameter %q", rt.pattern, m[1]))
			}
			delete(declared, m[1])
		}
		for name := range declared {
			problems = append(problems, fmt.Sprintf("%s: path parameter %q is not in the path", rt.pattern, name))
		}
		id, _ := op["operationId"].(string)
		switch other, dup := opIDs[id]; {
		case id == "":
			problems = append(problems, rt.pattern+": no operationId")
		case dup:
			problems = append(problems, fmt.Sprintf("%s: operationId %q is also used by %s", rt.pattern, id, other))
		default:
			opIDs[id] = rt.pattern
		}
	}
	for path, item := range paths {
		item, _ := item.(map[string]any)
		for _, m := range specMethods {
			if _, ok := item[m]; ok && !inTable[m+" "+path] {
				problems = append(problems, fmt.Sprintf("openapi.yaml has %s %s, but no route does", strings.ToUpper(m), path))
			}
		}
	}
	slices.Sort(problems)
	return problems
}

// resolveParam follows a "#/components/parameters/..." reference.
func resolveParam(spec map[string]any, p any) map[string]any {
	pm, _ := p.(map[string]any)
	ref, ok := pm["$ref"].(string)
	if !ok {
		return pm
	}
	name, ok := strings.CutPrefix(ref, "#/components/parameters/")
	if !ok {
		return nil
	}
	components, _ := spec["components"].(map[string]any)
	params, _ := components["parameters"].(map[string]any)
	pm, _ = params[name].(map[string]any)
	return pm
}

func servedSpec(t *testing.T) map[string]any {
	t.Helper()
	doc, err := openAPI()
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(doc.body, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// TestOpenAPIRoutes checks that openapi.yaml describes exactly the routes of
// the route table, with the security their access requires.
func TestOpenAPIRoutes(t *testing.T) {
	routes := (&Server{}).routes()
	for _, p := range compareSpec(routes, servedSpec(t)) {
		t.Error(p)
	}
	var ui, catchAll []string
	for _, rt := range routes {
		if rt.ui {
			ui = append(ui, rt.pattern)
		}
		if rt.catchAll {
			catchAll = append(catchAll, rt.pattern)
		}
	}
	if !slices.Equal(catchAll, []string{"/api/"}) {
		t.Errorf("catch-all routes left out of the spec: %q, want only /api/", catchAll)
	}
	// The page of the providers' redirect (pklnx/archivum#3) and the
	// confirm page of a device sign-in (#184) are the UI.
	want := []string{"GET /{$}", "GET /oauth/callback", "GET /device/authorize", "GET /assets/"}
	for _, path := range uipkg.RootPaths() {
		want = append(want, "GET "+path)
	}
	if !slices.Equal(ui, want) {
		t.Errorf("routes left out of the spec: %q, want %q", ui, want)
	}
}

func TestCompareSpec(t *testing.T) {
	session := []any{map[string]any{"session": []any{}}}
	param := []any{map[string]any{"name": "id", "in": "path"}}
	spec := func(paths map[string]any) map[string]any {
		return map[string]any{"security": session, "paths": paths}
	}
	op := func(id string) map[string]any { return map[string]any{"operationId": id} }
	routes := []route{
		{pattern: "GET /api/things", auditor: true},
		{pattern: "DELETE /api/things/{id}"},
		{pattern: "GET /healthz", access: accessPublic},
		{pattern: "GET /{$}", access: accessPublic, ui: true},
		{pattern: "/api/", catchAll: true},
	}
	good := func() map[string]any {
		return map[string]any{
			"/api/things":      map[string]any{"get": map[string]any{"operationId": "list", "x-auditor": true}},
			"/api/things/{id}": map[string]any{"parameters": param, "delete": op("remove")},
			"/healthz":         map[string]any{"get": map[string]any{"operationId": "health", "security": []any{}}},
		}
	}
	for _, c := range []struct {
		name   string
		change func(paths map[string]any)
		want   string
	}{
		{"complete", func(map[string]any) {}, ""},
		{"route without operation", func(p map[string]any) { delete(p, "/api/things") },
			"no operation in openapi.yaml for GET /api/things"},
		{"operation without route", func(p map[string]any) { p["/api/other"] = map[string]any{"post": op("other")} },
			"openapi.yaml has POST /api/other, but no route does"},
		{"public route without security override", func(p map[string]any) { p["/healthz"] = map[string]any{"get": op("health")} },
			"GET /healthz: security is"},
		{"session route declared public", func(p map[string]any) {
			p["/api/things"] = map[string]any{"get": map[string]any{"operationId": "list", "security": []any{}}}
		}, "GET /api/things: security is"},
		{"missing path parameter", func(p map[string]any) { p["/api/things/{id}"] = map[string]any{"delete": op("remove")} },
			`DELETE /api/things/{id}: no path parameter "id"`},
		{"duplicate operationId", func(p map[string]any) { p["/api/things/{id}"].(map[string]any)["delete"] = op("list") },
			`operationId "list" is also used by`},
		{"auditor route without x-auditor", func(p map[string]any) { p["/api/things"] = map[string]any{"get": op("list")} },
			"GET /api/things: x-auditor is false, want true"},
		{"x-auditor on a route outside the allowlist", func(p map[string]any) {
			p["/api/things/{id}"] = map[string]any{"parameters": param, "delete": map[string]any{"operationId": "remove", "x-auditor": true}}
		}, "DELETE /api/things/{id}: x-auditor is true, want false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			paths := good()
			c.change(paths)
			got := strings.Join(compareSpec(routes, spec(paths)), "\n")
			if c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	// A referenced path parameter counts.
	paths := good()
	paths["/api/things/{id}"].(map[string]any)["parameters"] = []any{map[string]any{"$ref": "#/components/parameters/id"}}
	s := spec(paths)
	s["components"] = map[string]any{"parameters": map[string]any{"id": param[0]}}
	if got := compareSpec(routes, s); len(got) > 0 {
		t.Errorf("with a $ref: %q", got)
	}
}

func TestYAMLToJSON(t *testing.T) {
	src := `
responses:
  "200": ok
  404: missing
date: 2026-10-11
flag: true
count: 3
ratio: 0.5
nothing: null
list: [a, 1]
base: &b {x: 1}
copy: *b
`
	got, err := yamlToJSON([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var gotV, wantV any
	want := `{"responses": {"200": "ok", "404": "missing"}, "date": "2026-10-11", "flag": true, "count": 3,
		"ratio": 0.5, "nothing": null, "list": ["a", 1], "base": {"x": 1}, "copy": {"x": 1}}`
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Errorf("got %s", got)
	}

	for _, bad := range []string{"a: 1\na: 2\n", "<<: {a: 1}\n", "? [a]\n: 1\n", "x: .nan\n"} {
		if _, err := yamlToJSON([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// TestServeOpenAPI checks that the spec is public and answers conditional
// requests.
func TestServeOpenAPI(t *testing.T) {
	h := New(nil, nil, slog.New(slog.DiscardHandler), Options{}).Handler()
	get := func(etag string) *http.Response {
		req := httptest.NewRequest(http.MethodGet, openAPIPath, nil)
		req.Host = "localhost"
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}
	resp := get("")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" ||
		resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	var served map[string]any
	if err := json.Unmarshal(body, &served); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served, servedSpec(t)) || served["openapi"] != "3.1.0" {
		t.Error("served JSON differs from the converted YAML")
	}
	etag := resp.Header.Get("ETag")
	if len(etag) != 66 {
		t.Fatalf("ETag %q", etag)
	}
	if resp := get(etag); resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", resp.StatusCode)
	}
}

// TestAuthenticateByRoute checks the route table's access without a
// database: requests without a session never reach the store.
func TestAuthenticateByRoute(t *testing.T) {
	h := New(nil, nil, slog.New(slog.DiscardHandler), Options{}).Handler()
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/healthz", 200},
		{"GET", openAPIPath, 200},
		{"GET", "/api/status", 401},
		{"GET", "/api/messages/" + strings.Repeat("a", 64), 401},
		{"POST", "/api/sync", 401},
		{"GET", "/api/users", 401},
		{"GET", "/api/does-not-exist", 401},
		// A login path with a method no route takes is not public.
		{"PUT", "/api/session", 401},
		{"POST", openAPIPath, 401},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Host = "localhost"
		req.Header.Set("Origin", "http://localhost")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

// compareSchema lists the differences between the JSON fields of a struct
// type and the properties of an OpenAPI schema. With required set, every
// field without omitempty must be in the schema's required list.
func compareSchema(typ reflect.Type, schema map[string]any, required bool) []string {
	var problems []string
	props, _ := schema["properties"].(map[string]any)
	req := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, r := range list {
			name, _ := r.(string)
			req[name] = true
		}
	}
	fields := map[string]bool{}
	for f := range typ.Fields() {
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = true
		if _, ok := props[name]; !ok {
			problems = append(problems, fmt.Sprintf("field %q is not in the schema", name))
		}
		if required && !strings.Contains(opts, "omitempty") && !req[name] {
			problems = append(problems, fmt.Sprintf("field %q is always sent but not required", name))
		}
	}
	for name := range props {
		if !fields[name] {
			problems = append(problems, fmt.Sprintf("property %q has no field", name))
		}
	}
	for name := range req {
		if !fields[name] {
			problems = append(problems, fmt.Sprintf("required %q has no field", name))
		}
	}
	slices.Sort(problems)
	return problems
}

// TestSchemasMatchStructs checks that the schemas of the account and status
// answers have exactly the fields of the structs the handlers encode.
func TestSchemasMatchStructs(t *testing.T) {
	schemas, _ := servedSpec(t)["components"].(map[string]any)["schemas"].(map[string]any)
	for _, c := range []struct {
		value    any
		schema   string
		required bool
	}{
		{accountsResponse{}, "Accounts", true},
		{accountJSON{}, "Account", true},
		{syncJSON{}, "SyncState", true},
		{statusAccount{}, "AccountStatus", true},
		{accountInput{}, "AccountInput", false},
		{fillInput{}, "FillInput", false},
		{fillServerInput{}, "FillServer", false},
		{fillJSON{}, "Fill", true},
		{fillFolderJSON{}, "FillFolder", true},
		{firstReceivedJSON{}, "FirstReceived", true},
		{locationJSON{}, "Location", true},
		{purgePreviewJSON{}, "PurgePreview", true},
		{accountPurgeJSON{}, "AccountPurge", true},
		{sharedAccountJSON{}, "SharedAccount", true},
		{sharedWithJSON{}, "AccountShare", true},
		{addressAccessJSON{}, "AddressAccess", true},
		{userAddressAccessJSON{}, "UserAddressAccess", true},
		{adminUserJSON{}, "AdminUser", true},
		{userAccountJSON{}, "UserAccount", true},
		{groupRefJSON{}, "GroupRef", true},
		{groupJSON{}, "Group", true},
		{groupInput{}, "GroupInput", false},
		{usageAdminJSON{}, "UsageAdmin", true},
		{usageInstanceJSON{}, "UsageInstance", true},
		{usageDiskJSON{}, "UsageDisk", true},
		{usageFigureJSON{}, "UsageFigure", true},
		{usageGroupJSON{}, "UsageGroup", true},
		{usageAccountJSON{}, "UsageAccount", true},
		{usageMemberJSON{}, "UsageMember", true},
		{usageOwnAccountJSON{}, "UsageOwnAccount", true},
		{retentionRuleJSON{}, "RetentionRule", true},
		{retentionAccountJSON{}, "RetentionAccount", true},
		{legalHoldJSON{}, "LegalHold", true},
		{smtpCredentialJSON{}, "SMTPCredential", true},
		{smtpCredentialsJSON{}, "SMTPCredentials", true},
		{oauthFinishJSON{}, "OAuthFinish", true},
		{deviceAuthRequestJSON{}, "DeviceAuthRequest", false},
		{devicePreviewJSON{}, "DevicePreview", true},
		{deviceRedirectJSON{}, "DeviceRedirect", true},
		{deviceTokenJSON{}, "DeviceToken", true},
		{deviceTokenError{}, "OAuthError", true},
		{deviceJSON{}, "Device", true},
		{offlineAccountsJSON{}, "OfflineAccounts", true},
		{offlineAccountJSON{}, "OfflineAccount", true},
		{offlineFolderJSON{}, "OfflineFolder", true},
		{offlineChangesJSON{}, "OfflineChanges", true},
		{offlineAccountTagJSON{}, "OfflineAccountTag", true},
		{offlineRemovalJSON{}, "OfflineRemoval", true},
		{offlineLocationsJSON{}, "OfflineLocations", true},
		{offlineLocationJSON{}, "OfflineLocation", true},
		{auditEntryJSON{}, "AuditEntry", true},
		{annotationsJSON{}, "Annotations", true},
		{annotationJSON{}, "Annotation", true},
		{annotationResultJSON{}, "AnnotationResult", true},
		{annotationChangesJSON{}, "AnnotationChanges", false},
	} {
		s, ok := schemas[c.schema].(map[string]any)
		if !ok {
			t.Errorf("no schema %s", c.schema)
			continue
		}
		for _, p := range compareSchema(reflect.TypeOf(c.value), s, c.required) {
			t.Errorf("%s: %s", c.schema, p)
		}
	}
}

func TestCompareSchema(t *testing.T) {
	type thing struct {
		A string `json:"a"`
		B string `json:"b,omitempty"`
		C string `json:"-"`
	}
	schema := func(props []string, req ...string) map[string]any {
		p := map[string]any{}
		for _, n := range props {
			p[n] = map[string]any{}
		}
		r := []any{}
		for _, n := range req {
			r = append(r, n)
		}
		return map[string]any{"properties": p, "required": r}
	}
	typ := reflect.TypeOf(thing{})
	for _, c := range []struct {
		name   string
		schema map[string]any
		want   string
	}{
		{"match", schema([]string{"a", "b"}, "a"), ""},
		{"missing property", schema([]string{"a"}, "a"), `field "b" is not in the schema`},
		{"extra property", schema([]string{"a", "b", "c"}, "a"), `property "c" has no field`},
		{"not required", schema([]string{"a", "b"}), `field "a" is always sent but not required`},
		{"required without field", schema([]string{"a", "b"}, "a", "x"), `required "x" has no field`},
	} {
		got := strings.Join(compareSchema(typ, c.schema, true), "\n")
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
