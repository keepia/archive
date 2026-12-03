package formatlabels

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// labels are the names that keep the product's old name on purpose: renaming
// one makes encrypted blobs, keyrings, key checks, recovery codes, pending
// confirmation codes, attestations or export statements unreadable, logs
// everyone out, drops users' preferences, separates a 1.6 process from a 1.7
// process during an upgrade, or breaks a receiver's filter. Each is written
// exactly as in its source file, with the name it is bound to, so a search
// and replace that reaches one fails here. Known-answer tests cover some of
// them too (internal/blobcrypt/testdata, internal/attest); this list is the
// one place that names all of them.
var labels = []struct{ file, text string }{
	// Encryption at rest (blob format and keyring v1).
	{"internal/blobcrypt/format.go", `const blobInfo = "mail-archive blob v1"`},
	{"internal/blobcrypt/kek.go", `const fingerprintInfo = "mail-archive kek fingerprint v1"`},
	{"internal/blobcrypt/keyring.go", `const KeyringFormat = "mail-archive keyring 1"`},
	{"internal/blobcrypt/keyring.go", `slotWrapInfo = "mail-archive keyslot v1"`},
	{"internal/blobcrypt/keyring.go", `bodyKeyInfo  = "mail-archive keyring body v1"`},
	{"internal/blobcrypt/keyring.go", `slotAADTag   = "mail-archive keyslot v1\x00"`},
	{"internal/blobcrypt/keyring.go", `bodyAADTag   = "mail-archive keyring v1\x00"`},
	// The secret key's check value, recovery codes, alert-mail codes.
	{"internal/crypto/keycheck.go", `const keyCheckInput = "mail-archive secret key check v1"`},
	{"internal/auth/totp.go", `k.Write([]byte("mail-archive recovery codes v1"))`},
	{"internal/store/alert_mail.go", `[]byte("mail-archive notify-email code\x00" + strconv.FormatInt(userID, 10) + "\x00" + code)`},
	// Attestations and the GoBD export statement (format v1).
	{"internal/attest/attest.go", `b.WriteString("mail-archive attestation v1\n")`},
	{"internal/attest/leaves.go", `const leavesHeader = "mail-archive leaves v1\n"`},
	{"internal/attest/statement.go", `const StatementHeader = "mail-archive export v1\n"`},
	// Format 2 of both: the headers and the ML-DSA-65 contexts.
	{"internal/attest/attest.go", `b.WriteString("mail-archive attestation v2\n")`},
	{"internal/attest/attest.go", `attestContext = "keepia-archive attestation v2"`},
	{"internal/attest/statement.go", `StatementHeaderV2 = "mail-archive export v2\n"`},
	{"internal/attest/statement.go", `statementContext = "keepia-archive export statement v2"`},
	// Sessions, the job queue's channel and the application names.
	{"internal/web/auth.go", `cookieName       = "mail_archive_session"`},
	{"internal/store/jobs.go", `const JobsChannel = "mail_archive_jobs"`},
	{"internal/store/queries/jobs.sql", `pg_notify('mail_archive_jobs', `},
	{"internal/store/jobs.go", `const JobListenerApp = "mail-archive jobs listener"`},
	{"internal/store/writers.go", `return "mail-archive writer " + command`},
	{"internal/store/writers.go", `return "mail-archive encryption " + command`},
	// The webhook header under its old name, sent next to the new one (until 2.0).
	{"internal/notify/webhook.go", `oldIDHeader = "X-Mail-Archive-Id"`},
	// The web UI's stored preferences.
	{"web/src/i18n.ts", `const KEY = "mail-archive.language";`},
	{"web/src/theme.ts", `const KEY = "mail-archive.theme";`},
	{"web/src/sidebarState.ts", "const key = (user: string) => `mail-archive.sidebar.${user}`;"},
	{"web/src/sidebarLayout.ts", "const key = (user: string) => `mail-archive.sidebar-layout.${user}`;"},
}

func TestLabelsNeverChange(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, l := range labels {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(l.file)))
		if err != nil {
			t.Error(err)
			continue
		}
		if n := strings.Count(string(src), l.text); n != 1 {
			t.Errorf("%s: %d times, want once: %s", l.file, n, l.text)
		}
	}
}
