package archive

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// TestGroupEnvelopeReadableAfterSeparation (#71, Done-when 2; the second
// half of the plan's form-rule test, #22): the smtp account g of a
// deduplicating group receives m1 onto the group's row, which h holds too.
// g is switched to its own store and is enabling: an SMTP retry of m1
// merges a recipient into the envelope on the group's plaintext row, and a
// new message m2 goes into g's store sealed, with a sealed envelope. The
// separation then copies m1 into g's store and moves g's location there.
// Afterwards the message view and the GoBD export read both envelopes:
// m1's plaintext one on its new row, m2's sealed one, bound to its
// location. Counter-proofs, each applied and run: skip the envelope in
// ListLocations, and m2's view shows no recipients ("view of m2"); skip
// it in GoBDLocations, and the export's m2 has none ("GoBD").
func TestGroupEnvelopeReadableAfterSeparation(t *testing.T) {
	e := newSplitEnv(t)
	e.st.SetContentKeys(storetest.ContentKeys(t))
	dedup, err := e.st.CreateGroupWith(e.ctx, "Dedup", true)
	if err != nil {
		t.Fatal(err)
	}
	acc := map[string]*store.Account{}
	var gina int64
	for _, name := range []string{"g", "h"} {
		u, err := e.st.CreateUserInGroup(e.ctx, store.NewUser{Name: name + "user", PasswordHash: "h", GroupID: dedup.ID})
		if err != nil {
			t.Fatal(err)
		}
		if name == "g" {
			gina = u.ID
		}
		a := &store.Account{Name: name, Enabled: true, OwnerID: &u.ID}
		if err := e.st.CreateSMTPAccount(e.ctx, a, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		acc[name] = a
	}
	received := time.Date(2010, 3, 6, 9, 0, 0, 0, time.UTC)
	deliver := func(a *store.Account, msg string, rcpts ...string) string {
		t.Helper()
		meta, err := PutMeta(e.ctx, e.st, e.blobs, strings.NewReader(splitRaw(msg)), a.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		env := store.Envelope{MailFrom: "absender@example.com", RcptTo: rcpts, ReceivedAt: received, HELO: "mx.example"}
		if _, err := e.st.ReceiveMessage(e.ctx, a.ID, meta, env, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		return meta.SHA256
	}
	m1 := deliver(acc["g"], "m1", "erste@example.com")
	deliver(acc["h"], "m1", "andere@example.com")
	sw, err := e.st.SwitchStore(e.ctx, acc["g"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, e.url, acc["g"].ID, store.ContentEnabling)
	deliver(acc["g"], "m1", "zweite@example.com")
	m2 := deliver(acc["g"], "m2", "dritte@example.com")
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, store.SeparateAccountJob(acc["g"].ID, sw.To).Key); s != "done" {
		t.Fatalf("separation: %s\n%s", s, e.logs.String())
	}
	// After the separation: both of g's locations are in its store, m1's
	// envelope plaintext on the copy, m2's sealed.
	forms := e.strings(`SELECT format('%s %s %s', left(l.message_sha256, 8), l.store_id = $2, ev.crypt_version)
		FROM envelopes ev JOIN message_locations l ON l.id = ev.location_id JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 ORDER BY 1`, acc["g"].ID, sw.To)
	want := []string{m1[:8] + " t 0", m2[:8] + " t 1"}
	slices.Sort(want)
	if !slices.Equal(forms, want) {
		t.Fatalf("envelopes of g: %v, want %v", forms, want)
	}
	expect := map[string][]string{m1: {"erste@example.com", "zweite@example.com"}, m2: {"dritte@example.com"}}
	sc := storetest.Viewer(t, e.st, gina)
	for sha, rcpts := range expect {
		d, err := e.st.GetMessageDetail(e.ctx, sc, sha)
		if err != nil || len(d.Locations) != 1 || d.Locations[0].Envelope == nil {
			t.Fatalf("view of %s: %+v %v", sha[:8], d, err)
		}
		if env := d.Locations[0].Envelope; env.MailFrom != "absender@example.com" || env.HELO != "mx.example" || !slices.Equal(env.RcptTo, rcpts) {
			t.Errorf("view of %s: envelope %+v", sha[:8], env)
		}
		if d.Subject != map[string]string{m1: "m1", m2: "m2"}[sha] {
			t.Errorf("view of %s: subject %q", sha[:8], d.Subject)
		}
	}
	conn, err := e.st.GoBDConn(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	got := map[string][]string{}
	err = conn.Snapshot(e.ctx, func(g *store.GoBDSnapshot) error {
		return g.Locations(e.ctx, store.GoBDFilter{Scope: sc, MaxLocationID: math.MaxInt64}, false, func(l *store.GoBDLocation) error {
			if l.EnvelopeFrom != "absender@example.com" {
				t.Errorf("GoBD: MAIL FROM of %s: %q", l.SHA256[:8], l.EnvelopeFrom)
			}
			got[l.SHA256] = l.EnvelopeTo
			return nil
		})
	})
	if err != nil || len(got) != 2 || !slices.Equal(got[m1], expect[m1]) || !slices.Equal(got[m2], expect[m2]) {
		t.Fatalf("GoBD: %v %v", got, err)
	}
}
