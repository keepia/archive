package archive

import (
	"context"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestAttestAcrossContentMigration: an archive as 1.9.0 leaves it (schema
// 00049), with message rows, an attachment text and an envelope, attested
// there; the upgrade through 00053 (#22, part 1a), its rollback and the
// upgrade again keep the attestation chain verifying with the same leaves
// (seq and sha256), keep every row's content, and new mail afterwards is
// attested as before. Counter-proof: let 00053 rewrite the rows it
// changes with new numbers (UPDATE messages SET seq = DEFAULT at the end
// of its Up section, with the identity's OVERRIDING), and the check notes
// each attested message as re-archived: the test fails at "the check
// after the upgrade".
func TestAttestAcrossContentMigration(t *testing.T) {
	s := newAttestSetup(t)
	ctx := context.Background()
	s.save(t, 1, 2, 3)
	c := s.conn(t)
	var loc int64
	var sid int64
	if err := c.QueryRow(ctx, `SELECT l.id, l.store_id FROM message_locations l WHERE l.message_sha256 = $1`, attestSHA(1)).Scan(&loc, &sid); err != nil {
		t.Fatal(err)
	}
	for q, args := range map[string][]any{
		`UPDATE messages SET subject = 'Rechnung ' || right(sha256, 1), body_text = 'Text', thread_id = 'tid@example.com'`: nil,
		`INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
			VALUES ($1, $2, 0, 'a.pdf', 'ok', 'Anhang')`: {attestSHA(1), sid},
		`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo, addr_keys)
			VALUES ($1, 'a@example.com', '{b@example.com}', 'b@example.com', 'mx', '{a@example.com,b@example.com}')`: {loc},
	} {
		if _, err := c.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Back to 1.9.0's schema.
	storetest.DownAbove(t, s.st, 55)
	for _, want := range []string{"00055", "00054", "00053", "00052", "00051", "00050"} {
		if m, err := s.st.MigrateDown(ctx); err != nil || !strings.Contains(m, want) {
			t.Fatalf("down to 1.9.0: %s %v", m, err)
		}
	}
	first := s.attest(t)
	if first.Entry.MessagesCount != 3 {
		t.Fatalf("the attestation in 1.9.0: %+v", first.Entry)
	}
	content := func() string {
		t.Helper()
		var out string
		if err := c.QueryRow(ctx, `SELECT string_agg(m.seq || ':' || m.sha256 || ':' || m.subject || ':' || m.body_text || ':' || m.thread_id, ',' ORDER BY m.seq)
			|| (SELECT string_agg(x.body_text, ',') FROM attachment_texts x)
			|| (SELECT string_agg(e.mail_from || e.rcpt_text || e.helo, ',') FROM envelopes e) FROM messages m`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := content()
	clean := func(what string) {
		t.Helper()
		if found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 || res.Problems() != 0 || len(res.Notes) != 0 {
			t.Fatalf("%s: %v %+v", what, found, res)
		}
		if got := content(); got != want {
			t.Fatalf("%s: content %q, want %q", what, got, want)
		}
	}
	if _, err := s.st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	clean("the check after the upgrade")
	storetest.DownAbove(t, s.st, 55)
	for _, want := range []string{"00055", "00054", "00053"} {
		if m, err := s.st.MigrateDown(ctx); err != nil || !strings.Contains(m, want) {
			t.Fatalf("down: %s %v", m, err)
		}
	}
	clean("the check after the rollback")
	if _, err := s.st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	clean("the check after the second upgrade")

	s.save(t, 4)
	second := s.attest(t)
	if second.Entry.MessagesCount != 1 || second.Entry.Total != 4 {
		t.Fatalf("the attestation after the upgrade: %+v", second.Entry)
	}
	if found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 || res.Problems() != 0 || len(res.Notes) != 0 {
		t.Fatalf("the check after new mail: %v %+v", found, res)
	}
	s.checkFileMatchesDB(t)
}
