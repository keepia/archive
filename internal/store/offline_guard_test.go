package store

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// offlineTableWrite matches a statement (normalizeSQL) that writes one of
// the five tables behind an offline copy (#245).
var offlineTableWrite = regexp.MustCompile(`\b(?:insert into|update(?: only)?|delete from(?: only)?|merge into|copy) (?:public\.)?` +
	`(message_locations|messages|attachment_texts|attachment_index_state|envelopes)\b`)

// offlineWriters are the queries that write those tables, by the event
// that covers them, with its test in offline_test.go. A new query needs an
// event, or belongs to one of these, before it is added here.
var offlineWriters = map[string][]string{
	"new mail (TestOfflineLocationEvents, TestOfflineFillEvents)": {
		"InsertMessage", "InsertSealedMessage", "UpsertLocation", "InsertReceivedLocation", "InsertFilledLocation",
		"InsertEnvelope", "InsertSealedEnvelope", "ConvertLegacyFillBatch",
	},
	"flags, gone and back (TestOfflineLocationEvents)": {"ReconcileFolder", "MarkFolderVanished"},
	"recipients added (TestOfflineLocationEvents)":     {"SetEnvelopeRecipients", "SetSealedEnvelope", "SetPlainEnvelope"},
	"retention and purge (TestOfflineLocationEvents, TestOfflineAccountEvents)": {
		"DeleteLocationsOf", "DeleteAccountLocationsOf", "DeleteMessagesOf",
	},
	"split and separation (TestOfflineSplit, TestOfflineCascade)": {
		"InsertSplitCopy", "CopyAttachmentTexts", "CopyAttachmentState", "MoveHolderLocations", "MoveRowToStore",
	},
	"extraction and OCR (TestOfflineTextTags)": {
		"SetIndexData", "SetSealedIndexData", "MarkAttachmentsIndexed", "UpgradeAttachmentsIndexed", "DeleteAttachmentTexts",
		"InsertAttachmentText", "InsertSealedAttachmentText", "SetAttachmentOCRText", "SetSealedAttachmentOCRText", "MarkAttachmentOCRTried",
	},
	"attachment text released (TestOfflineTextTags)": {"SetAttachmentTextOK", "RepairAttachmentTextNoAttachment"},
	"switch of content encryption: no entry for texts, a new envelope value (TestOfflineTextTags, TestOfflineSwitchEnvelopes)": {
		"SealMessageRow", "UnsealMessageRow", "SealAttachmentText", "UnsealAttachmentText",
	},
	"not delivered: the attestation number, the derived address keys": {"RenumberMessages", "SetEnvelopeAddressKeys"},
}

// TestOfflineWriters: every query that writes the five tables is listed
// with the event that covers it, and no other Go string writes them.
// Counter-proof: take a query out of the list, or add an UPDATE of
// messages to queries/.
func TestOfflineWriters(t *testing.T) {
	event := map[string]string{}
	for e, names := range offlineWriters {
		for _, n := range names {
			event[n] = e
		}
	}
	queries := queryTextsByName(t, "queries")
	for name, sql := range queries {
		if offlineTableWrite.MatchString(sql) && event[name] == "" {
			t.Errorf("query %s writes a table of the offline copies: name the event that covers it in offlineWriters", name)
		}
	}
	for name := range event {
		if !offlineTableWrite.MatchString(queries[name]) {
			t.Errorf("query %s of offlineWriters writes none of the tables", name)
		}
	}
	fset, files := moduleGoFiles(t)
	for path, f := range files {
		if filepath.Base(filepath.Dir(path)) == "storetest" {
			continue // test helpers
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && offlineTableWrite.MatchString(normalizeSQL(s)) {
				t.Errorf("%s: raw SQL writes a table of the offline copies; make it a query in internal/store/queries", fset.Position(lit.Pos()))
			}
			return true
		})
	}
}
