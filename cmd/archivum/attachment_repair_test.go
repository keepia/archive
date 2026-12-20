package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// TestAttachmentRepairSchedule (#539, part 2): the repair runs at start
// and on every tick (a fake clock). A location written with the column's
// default after the message was done (as a process before 1.6.0 does),
// whose message has no queued job, is queued by the next pass; the
// following pass queues nothing; a location of a message without an
// attachment gets its flag.
func TestAttachmentRepairSchedule(t *testing.T) {
	st, conn := jobsEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	acc := &store.Account{Kind: store.KindImport, Name: "alt"}
	if err := st.CreateAccount(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetOrCreateFolder(context.Background(), acc.ID, "INBOX"); err != nil {
		t.Fatal(err)
	}
	// The rows in the account's store (#35), where its locations go.
	sid, err := st.AccountStoreID(context.Background(), acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO messages (store_id, sha256, size, stored_path, has_attachment) VALUES ($1, lpad('a', 64, '0'), 1, 'x', true), ($1, lpad('b', 64, '0'), 1, 'x', false)`, sid)
	exec(`INSERT INTO attachment_index_state (store_id, message_sha256, version) VALUES ($2, lpad('a', 64, '0'), $1)`, store.AttachmentIndexVersion, sid)
	tick := make(chan time.Time)
	passes := make(chan store.RepairResult, 4)
	r := &attachmentRepair{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), tick: tick,
		repaired: func(res store.RepairResult, err error) {
			if err != nil {
				t.Errorf("repair: %v", err)
			}
			passes <- res
		}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.run(ctx)
	}()
	next := func(what string) store.RepairResult {
		t.Helper()
		select {
		case res := <-passes:
			return res
		case <-time.After(testwait.Limit(t)):
			t.Fatalf("no pass %s", what)
		}
		return store.RepairResult{}
	}
	if res := next("at start"); res.Queued != 0 || res.Cleared != 0 {
		t.Errorf("at start: %+v", res)
	}
	// As 1.5.x after the upgrade: locations without the column.
	exec(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		SELECT $1, s, (SELECT id FROM folders), 1, n FROM (VALUES (lpad('a', 64, '0'), 1), (lpad('b', 64, '0'), 2)) v (s, n)`, sid)
	tick <- time.Now()
	if res := next("on the tick"); res.Queued != 1 || res.Cleared != 1 {
		t.Errorf("on the tick: %+v", res)
	}
	var state string
	var prio int
	if err := conn.QueryRow(context.Background(), `SELECT state, priority FROM jobs WHERE kind = $1 AND message_sha256 = lpad('a', 64, '0')`, store.JobAttachmentText).
		Scan(&state, &prio); err != nil || state != store.JobQueued || prio != store.PriorityBackfill {
		t.Errorf("job %s %d %v", state, prio, err)
	}
	tick <- time.Now()
	if res := next("on the second tick"); res.Queued != 0 || res.Cleared != 0 {
		t.Errorf("second tick: %+v", res)
	}
	cancel()
	<-done
}

// TestReindexRepairsAttachmentText: `./archivum reindex` runs the repair once
// before it works off the queue, so installations that run only sync or
// import from cron catch up on locations that a process before 1.6.0
// stored after the upgrade: a done message's location without the flag
// and without a job is extracted again and then shows the text; a
// location of a message without an attachment gets the flag.
func TestReindexRepairsAttachmentText(t *testing.T) {
	st, conn := jobsEnv(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	blobs, err := blobstore.New(os.Getenv(config.EnvDataDir))
	if err != nil {
		t.Fatal(err)
	}
	raw := "Subject: alt\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--b\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=\"liste.csv\"\r\n\r\nArtikel;Preis\r\n--b--\r\n"
	acc := &store.Account{Kind: store.KindImport, Name: "alt"}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	// The files and rows in the account's store (#35).
	sid, err := st.AccountStoreID(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	blob, _, err := blobs.Put(strings.NewReader(raw), blobstore.IntoStore(sid))
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := blobs.Put(strings.NewReader("Subject: ohne\r\n\r\nkein Anhang\r\n"), blobstore.IntoStore(sid))
	if err != nil {
		t.Fatal(err)
	}
	fo, err := st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO messages (store_id, sha256, size, stored_path, has_attachment, index_version) VALUES ($6, $1, 1, $2, true, $5), ($6, $3, 1, $4, false, $5)`,
		blob.SHA256, blob.Path, plain.SHA256, plain.Path, store.IndexVersion, sid)
	// Done before the upgrade; then a 1.5.x process stored both
	// locations without the column, and queued no job.
	exec(`INSERT INTO attachment_index_state (store_id, message_sha256, version) VALUES ($3, $1, $2)`, blob.SHA256, store.AttachmentIndexVersion, sid)
	exec(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid) VALUES ($4, $1, $3, 1, 1), ($4, $2, $3, 1, 2)`,
		blob.SHA256, plain.SHA256, fo.ID, sid)
	if err := runCmd(t, newReindexCmd(), ""); err != nil {
		t.Fatal(err)
	}
	var falseLocs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM message_locations WHERE NOT attachment_text_ok`).Scan(&falseLocs); err != nil || falseLocs != 0 {
		t.Errorf("%d locations without the flag after reindex, %v", falseLocs, err)
	}
	var state string
	if err := conn.QueryRow(ctx, `SELECT state FROM jobs WHERE kind = $1 AND message_sha256 = $2`, store.JobAttachmentText, blob.SHA256).Scan(&state); err != nil ||
		state != store.JobDone {
		t.Errorf("job %q, %v", state, err)
	}
}
