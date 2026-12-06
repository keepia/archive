package smtpd

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Content encryption (#22, part 1b): the SMTP receiver seals into the
// stores of encrypted accounts, one transaction to two accounts, and a
// retry merges into the sealed envelope. Without the content keys it
// answers 451 and stores nothing.
//
// Counter-proof: let ReceiveMessage write the envelope of a new location
// in plaintext (InsertEnvelope whatever the row's form): the trigger
// refuses it in the store of an account that is on, the delivery gets 451
// and the test fails at "first delivery".
func TestReceiveSealed(t *testing.T) {
	f := newFixture(t, nil)
	keys := storetest.ContentKeys(t)
	f.st.SetContentKeys(keys)
	ctx := context.Background()
	accs := map[string]*store.Account{}
	for name, addrs := range map[string][]string{"enc1": {"enc1@archive.test", "enc1b@archive.test"}, "enc2": {"enc2@archive.test"}} {
		// Without an owner: an account store of its own (#35).
		a := &store.Account{Name: name, Enabled: true}
		if err := f.st.CreateSMTPAccount(ctx, a, addrs); err != nil {
			t.Fatal(err)
		}
		storetest.SetContentState(t, f.dbURL, a.ID, store.ContentOn)
		accs[name] = a
	}
	raw := "From: zöqsender <sender@example.com>\r\nTo: alice@example.com\r\nSubject: zäqsubject\r\n" +
		"Message-ID: <zøqmsgid@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nzêqbody Grüße.\r\n"
	if err := f.send("sender@example.com", []string{"enc1@archive.test", "enc2@archive.test"}, raw); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if err := f.send("sender@example.com", []string{"enc1b@archive.test"}, raw); err != nil {
		t.Fatalf("retry: %v", err)
	}
	c, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	want := map[string][]string{"enc1": {"enc1@archive.test", "enc1b@archive.test"}, "enc2": {"enc2@archive.test"}}
	for name, a := range accs {
		st, err := f.st.AccountStoreID(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		rows := storetest.Messages(t, f.dbURL, keys, st)
		if len(rows) != 1 || rows[0].CryptVersion != 1 || rows[0].Content.Subject != "zäqsubject" || rows[0].Content.Body != "zêqbody Grüße.\r\n" {
			t.Fatalf("%s: rows %+v", name, rows)
		}
		var loc int64
		if err := c.QueryRow(ctx, `SELECT l.id FROM message_locations l JOIN folders fo ON fo.id = l.folder_id WHERE fo.account_id = $1`, a.ID).Scan(&loc); err != nil {
			t.Fatal(err)
		}
		env, ok := storetest.Envelope(t, f.dbURL, keys, loc)
		if !ok || env.CryptVersion != 1 || env.MailFrom != "sender@example.com" || !slices.Equal(env.RcptTo, want[name]) {
			t.Errorf("%s: envelope %+v", name, env)
		}
	}
	if hits := storetest.FindMarkers(t, f.dbURL, []string{"zäqsubject", "zöqsender", "zøqmsgid", "zêqbody"}, map[string]string{"logs": f.logs.String()}); len(hits) > 0 {
		t.Fatalf("markers found: %v", hits)
	}

	// Without the content keys: 451, nothing stored (the two rows of the
	// first delivery stay).
	f.st.SetContentKeys(nil)
	err = f.send("sender@example.com", []string{"enc2@archive.test"}, raw+"other\r\n")
	if code(err) != 451 {
		t.Fatalf("delivery without the content keys: %v", err)
	}
	var n int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d messages: %v", n, err)
	}
}
