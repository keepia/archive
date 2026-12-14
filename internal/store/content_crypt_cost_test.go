package store_test

import (
	"os"
	"testing"
	"time"

	"github.com/keepia/archive/internal/store"
)

// TestContentCryptCost measures the conversion of the content_crypt job
// (#22, part 3a) on an account store of MAIL_ARCHIVE_BENCH_MESSAGES
// plaintext rows (default 100,000) of about 1.5 KB, a tenth with an
// attachment text of about 2 KB: the time of sealing them all and of
// decrypting them again, in batches as the job takes them, and the WAL
// each writes. The seed bypasses the triggers (session_replication_role,
// as a superuser). It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestContentCryptCost -v -timeout 2h ./internal/store/
func TestContentCryptCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 100000)
	f := newCryptFixture(t)
	f.exec(t, `SET session_replication_role = replica`)
	f.exec(t, `INSERT INTO messages (sha256, size, stored_path, store_id, message_id, subject, from_addr, to_addr, body_text, thread_id)
		SELECT 'e' || lpad(to_hex(i), 63, '0'), 1500, 'p' || i, $1, 'm' || i || '@example.com', 'Betreff Nummer ' || i,
		       'Absender ' || i || ' <a' || i || '@example.com>', 'b@example.com', repeat('Wort' || (i % 977) || ' ', 250), 'm' || i || '@example.com'
		FROM generate_series(1, $2::int) i`, f.sid, n)
	f.exec(t, `INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
		SELECT 'e' || lpad(to_hex(i), 63, '0'), $1, 1, 'anhang' || i || '.pdf', 'ok', repeat('Anhang' || (i % 331) || ' ', 300)
		FROM generate_series(10, $2::int, 10) i`, f.sid, n)
	f.exec(t, `SET session_replication_role = DEFAULT`)
	f.exec(t, `ANALYZE messages`)
	f.exec(t, `ANALYZE attachment_texts`)
	wal := func() int64 {
		var b int64
		if err := f.c.QueryRow(f.ctx, `SELECT pg_current_wal_lsn() - '0/0'::pg_lsn`).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, on := range []bool{true, false} {
		f.switchTo(t, on)
		w0, start := wal(), time.Now()
		batches := 0
		st, err := f.st.AccountContentState(f.ctx, f.enc.ID)
		if err != nil {
			t.Fatal(err)
		}
		for after := ""; ; batches++ {
			b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, st.State, after, store.ContentBatchRows, store.ContentBatchBytes)
			if err != nil {
				t.Fatal(err)
			}
			if b.End {
				break
			}
			after = b.Next
		}
		d := time.Since(start)
		if _, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID); err != nil || !done {
			t.Fatalf("finish %v: %v %v", on, done, err)
		}
		t.Logf("%s %d rows: %v in %d batches (%.0f rows/s), WAL %d MB", map[bool]string{true: "seal", false: "unseal"}[on],
			n, d.Round(time.Millisecond), batches, float64(n)/d.Seconds(), (wal()-w0)>>20)
	}
}
