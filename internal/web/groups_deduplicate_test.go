package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// groupsByName is GET /api/groups by name.
func (w *groupWorld) groupsByName(c credential) map[string]groupJSON {
	w.t.Helper()
	var out struct {
		Groups []groupJSON `json:"groups"`
	}
	status, body := w.send(c, "GET", "/api/groups")
	if status != http.StatusOK {
		w.t.Fatalf("GET /api/groups: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		w.t.Fatal(err)
	}
	m := map[string]groupJSON{}
	for _, g := range out.Groups {
		m[g.Name] = g
	}
	return m
}

// apiCode is the code of an error answer.
func apiCode(t *testing.T, body []byte) string {
	t.Helper()
	var e apiError
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return e.Code
}

// TestGroupDeduplicateAPI (#35, part 2): POST /api/groups takes the
// setting (off without it), PATCH changes it until the first account
// enters the group (then 409 group_setting_fixed), GET shows it with
// deduplicateFixed, each change is audited as group.deduplicate, and a bad
// body is 400. After the upgrade a group with accounts waits: GET shows
// deduplicate null and waiting, PATCH answers 409 group_choice_cli, and
// moving a user whose account is on the group store out of it is 409
// separate_storage. POST /api/users/{name}/separate-storage (admins)
// gives a's account its own store, audited, once; GET /api/status shows
// the open separation with its account, owner and group to admins only;
// then the move succeeds.
// Counter-proofs: drop the Deduplicate fields from ListGroups' Group (as
// before the fix in this change), and GET shows every group as waiting:
// the test fails at "after the creation". Let the handler take every
// switch for one made meanwhile (ErrOwnStore), and the answer names no
// account ("separate"). Leave the owner out of OpenSeparations, and the
// status has none ("status").
func TestGroupDeduplicateAPI(t *testing.T) {
	w := newGroupWorld(t)
	cx := w.creds["x"]
	for _, g := range []struct {
		body map[string]any
		want bool
	}{{map[string]any{"name": "An", "deduplicate": true}, true}, {map[string]any{"name": "Aus"}, false}} {
		status, body := w.sendJSON(cx, "POST", "/api/groups", g.body)
		var got groupJSON
		if status != http.StatusCreated || json.Unmarshal(body, &got) != nil || got.Deduplicate == nil || *got.Deduplicate != g.want ||
			got.Waiting || got.DeduplicateFixed {
			t.Fatalf("POST %v: %d %s", g.body, status, body)
		}
	}
	gs := w.groupsByName(cx)
	if an, aus := gs["An"], gs["Aus"]; an.Deduplicate == nil || !*an.Deduplicate || aus.Deduplicate == nil || *aus.Deduplicate || an.Waiting || aus.Waiting {
		t.Fatalf("after the creation: %+v %+v", an, aus)
	}
	if def := gs["Default"]; def.Deduplicate == nil || *def.Deduplicate || !def.DeduplicateFixed {
		t.Fatalf("Default with accounts: %+v", def)
	}
	aus := gs["Aus"]
	path := "/api/groups/" + jsonID(aus.ID)
	n := len(auditLog(t, w.st))
	if status, body := w.sendJSON(cx, "PATCH", path, map[string]any{"deduplicate": true}); status != http.StatusNoContent {
		t.Fatalf("PATCH open: %d %s", status, body)
	}
	if status, body := w.sendJSON(cx, "PATCH", path, map[string]any{"deduplicate": true}); status != http.StatusNoContent {
		t.Fatalf("PATCH unchanged: %d %s", status, body)
	}
	log := auditLog(t, w.st)[n:]
	if len(log) != 1 || log[0].Action != "group.deduplicate" || details(t, log[0])["group"] != "Aus" ||
		details(t, log[0])["from"] != false || details(t, log[0])["deduplicate"] != true {
		t.Fatalf("audit %+v", log)
	}
	for _, bad := range []map[string]any{{"deduplicate": "ja"}, {"deduplicate": true, "name": "x"}} {
		if status, body := w.sendJSON(cx, "PATCH", path, bad); status != http.StatusBadRequest {
			t.Errorf("PATCH %v: %d %s", bad, status, body)
		}
	}
	if status, _ := w.sendJSON(w.creds["a"], "PATCH", path, map[string]any{"deduplicate": false}); status != http.StatusForbidden {
		t.Errorf("PATCH as a member: %d", status)
	}

	// The first account fixes it.
	ctx := context.Background()
	u, err := w.st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: aus.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.CreateAccount(ctx, &store.Account{Kind: store.KindImport, Name: "x", OwnerID: &u.ID}); err != nil {
		t.Fatal(err)
	}
	status, body := w.sendJSON(cx, "PATCH", path, map[string]any{"deduplicate": false})
	if status != http.StatusConflict || apiCode(t, body) != errGroupSettingFixed {
		t.Fatalf("PATCH after the first account: %d %s", status, body)
	}
	if g := w.groupsByName(cx)["Aus"]; g.Deduplicate == nil || !*g.Deduplicate || !g.DeduplicateFixed {
		t.Fatalf("Aus after the first account: %+v", g)
	}

	// The upgrade: Default, with accounts, waits for its choice.
	c, err := pgx.Connect(ctx, w.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	if err := storetest.IntoLegacyStore(ctx, c); err != nil {
		t.Fatal(err)
	}
	storetest.DownStoreSplit(t, w.st)
	if m, err := w.st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00048") {
		t.Fatalf("down: %s %v", m, err)
	}
	if _, err := w.st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	def := w.groupsByName(cx)["Default"]
	if def.Deduplicate != nil || !def.Waiting || def.DeduplicateFixed {
		t.Fatalf("Default after the upgrade: %+v", def)
	}
	status, body = w.sendJSON(cx, "PATCH", "/api/groups/"+jsonID(def.ID), map[string]any{"deduplicate": true})
	if status != http.StatusConflict || apiCode(t, body) != errGroupChoiceCLI || !strings.Contains(string(body), "set-deduplicate") {
		t.Fatalf("PATCH of the waiting group: %d %s", status, body)
	}
	status, body = w.sendJSON(cx, "PATCH", "/api/users/a", map[string]any{"group": w.b.ID})
	if status != http.StatusConflict || apiCode(t, body) != errSeparateStorage {
		t.Fatalf("moving a out of the waiting group: %d %s", status, body)
	}

	// Separate storage (#35, part 3), then the move.
	if status, body := w.send(w.creds["a"], "POST", "/api/users/a/separate-storage"); status != http.StatusForbidden {
		t.Fatalf("separate as a member: %d %s", status, body)
	}
	n = len(auditLog(t, w.st))
	for _, want := range []string{`{"separated":["info"]}`, `{"separated":[]}`} {
		if status, body := w.send(cx, "POST", "/api/users/a/separate-storage"); status != http.StatusOK || strings.TrimSpace(string(body)) != want {
			t.Fatalf("separate: %d %s, want %s", status, body, want)
		}
	}
	if log := auditLog(t, w.st)[n:]; len(log) != 1 || log[0].Action != "account.storage_separate" || details(t, log[0])["phase"] != "start" {
		t.Fatalf("separate audit %+v", log)
	}
	var st struct {
		StorageSplit *storageSplitJSON `json:"storageSplit"`
		Separations  []separationJSON  `json:"separations"`
	}
	status, body = w.send(cx, "GET", "/api/status")
	if status != http.StatusOK || json.Unmarshal(body, &st) != nil || len(st.Separations) != 1 || st.Separations[0].Account != "info" ||
		st.Separations[0].Group == nil || *st.Separations[0].Group != "Default" || st.Separations[0].Owner == nil || *st.Separations[0].Owner != "a" {
		t.Fatalf("status: %d %s", status, body)
	}
	if status, body := w.send(w.creds["a"], "GET", "/api/status"); status != http.StatusOK || strings.Contains(string(body), "separations") {
		t.Fatalf("status of a member: %d %s", status, body)
	}
	if status, body := w.sendJSON(cx, "PATCH", "/api/users/a", map[string]any{"group": w.b.ID}); status != http.StatusOK {
		t.Fatalf("moving a after the separation: %d %s", status, body)
	}
}

func jsonID(id int64) string {
	b, _ := json.Marshal(id)
	return string(b)
}
