package store_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// inTrigger marks a column whose change writes a log entry.
const inTrigger = "logged"

// offlineColumns is the decision for every column of the five tables
// behind an offline copy (#245): logged by a trigger, or why not. A new
// column needs one, and if a device gets it, the trigger and, for a text,
// textTag.
var offlineColumns = map[string]map[string]string{
	"message_locations": {
		"flags": inTrigger, "gone_at": inTrigger, "folder_id": inTrigger, "store_id": inTrigger, "message_sha256": inTrigger,
		"uidvalidity": inTrigger, "uid": inTrigger, "internal_date": inTrigger, "attachment_text_ok": inTrigger,
		"id":           "never changes",
		"last_seen_at": "not delivered", "first_seen_at": "not delivered",
		"fill_id": "the origin of a location stays online", "import_id": "the origin of a location stays online",
	},
	"messages": {
		"index_version": inTrigger,
		"body_text":     "with index_version", "to_addr": "with index_version", "cc_addr": "with index_version",
		"attachment_names": "with index_version", "has_attachment": "with index_version", "in_reply_to": "with index_version",
		"reference_ids": "with index_version", "thread_id": "with index_version",
		"sha256": "written once", "size": "written once", "message_id": "written once", "subject": "written once",
		"from_addr": "written once", "sent_at": "written once", "sort_at": "written once",
		"created_at": "written once; in the tag of a message without a date",
		"store_id":   "reaches the locations by ON UPDATE CASCADE",
	},
	"attachment_texts": {
		"status": inTrigger, "ocr_version": inTrigger, "part_index": inTrigger,
		"message_sha256": "the key", "store_id": "reaches the locations by ON UPDATE CASCADE",
		"filename": "changes with the row only", "body_text": "changes with the row, the status or the storage form",
	},
	"attachment_index_state": {
		"version":        inTrigger,
		"message_sha256": "the key", "store_id": "reaches the locations by ON UPDATE CASCADE",
	},
	"envelopes": {
		"revision":  inTrigger,
		"mail_from": "with revision", "rcpt_to": "with revision", "received_at": "with revision", "client_ip": "with revision",
		"helo": "with revision", "crypt_version": "with revision", "crypt_key_id": "with revision", "sealed": "with revision",
		"location_id": "the key",
		"rcpt_text":   "derived, not delivered", "rcpt_tokens": "derived, not delivered", "addr_keys": "derived, not delivered",
	},
}

// TestOfflineColumns compares the decisions with the database: every
// column has one, and the triggers look at the logged ones, that of the
// revision at the columns it stands for. Counter-proof: add a column to
// one of the tables; take a column out of a trigger's WHEN.
func TestOfflineColumns(t *testing.T) {
	w := newOfflineWorld(t)
	for table, decided := range offlineColumns {
		rows, err := w.c.Query(w.ctx, `SELECT attname::text FROM pg_attribute WHERE attrelid = $1::text::regclass AND attnum > 0 AND NOT attisdropped`, table)
		w.must(err)
		columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
		w.must(err)
		decided = maps.Clone(decided)
		var when string
		w.must(w.c.QueryRow(w.ctx, `SELECT lower(string_agg(pg_get_triggerdef(oid), ' ')) FROM pg_trigger
			WHERE tgrelid = $1::text::regclass AND tgname LIKE '%offline%'`, table).Scan(&when))
		for _, c := range columns {
			why, ok := decided[c]
			if !ok && (table == "messages" || table == "attachment_texts") && storageColumn(c) {
				continue
			}
			if !ok {
				t.Errorf("%s.%s: no decision whether an offline copy needs it", table, c)
				continue
			}
			looked := strings.Contains(when, "new."+c+")") || strings.Contains(when, "new."+c+" ")
			if want := why == inTrigger || why == "with revision"; want != looked {
				t.Errorf("%s.%s: decision %q, but a trigger looks at it: %v", table, c, why, looked)
			}
			delete(decided, c)
		}
		for c := range decided {
			t.Errorf("%s.%s: a decision for a column that does not exist", table, c)
		}
	}
}

// storageColumn: the storage form of a text and what search makes
// of it; the content stays the same.
func storageColumn(c string) bool {
	return c == "stored_path" || c == "seq" || c == "split_from_seq" || c == "search" || c == "tokens" ||
		strings.HasPrefix(c, "crypt_") || strings.HasPrefix(c, "sealed") || strings.HasSuffix(c, "_tag") || strings.HasSuffix(c, "_tags")
}
