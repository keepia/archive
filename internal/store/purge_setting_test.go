package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPurgeSettingName (#164): the transaction-local setting that names the
// account a purge removes keeps its name mail_archive.purge_account. The
// retention guard of the released migrations 00030 and 00047 reads it by
// that name; renaming it in the query alone would make every purge fail the
// guard. Only a new migration that changes the guard too may rename it.
func TestPurgeSettingName(t *testing.T) {
	for _, c := range []struct{ file, text string }{
		{"queries/purge.sql", "SELECT set_config('mail_archive.purge_account', @account::text, true);"},
		{"db/purge.sql.go", "SELECT set_config('mail_archive.purge_account', $1::text, true)"},
		{"migrations/00030_account_purges.sql", "current_setting('mail_archive.purge_account', true)"},
		{"migrations/00047_message_stores.sql", "current_setting('mail_archive.purge_account', true)"},
	} {
		src, err := os.ReadFile(filepath.FromSlash(c.file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), c.text) {
			t.Errorf("%s does not hold %s", c.file, c.text)
		}
	}
}
