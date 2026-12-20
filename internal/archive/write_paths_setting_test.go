package archive_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// pathRaw is the message a write path stores in TestWritePathsPerSetting.
func pathRaw(path string) string {
	return fmt.Sprintf("Message-ID: <%s@example.com>\r\nFrom: a@example.com\r\nSubject: %s\r\n"+
		"Date: Fri, 5 Mar 2010 10:00:00 +0000\r\n\r\nBody of %s\r\n", path, path, path)
}

// TestWritePathsPerSetting: each write path (IMAP sync, a fill, a
// recurring fill, ./archivum import, journal import) stores a message for two
// accounts of a group that does not deduplicate as two rows and two
// files, one in each account's store, and for two accounts of a group
// that deduplicates, and of a group that waits for its choice after the
// upgrade, as one row and one file in the group's store (#42, Done-when 3
// and 4: both settings and the waiting state for every write path). SMTP
// delivery: TestReceivePerSetting in internal/smtpd. Counter-proofs:
// have account_store_for give every account its own store (IF false),
// and the deduplicating and the waiting group store two rows; have it
// treat a waiting group as off (customer_group_entry(gid) IS true), and
// the waiting group stores two; have PutFor write every file into store
// 0 (return store.LegacyStore), and no account's store has a file.
func TestWritePathsPerSetting(t *testing.T) {
	paths := []string{"sync", "fill", "recurring", "import", "journal"}
	var users []*imapmemserver.User
	for _, p := range []string{"sync", "fill", "recurring"} {
		u := imapmemserver.NewUser(p+"@example.com", "secret")
		imaptest.CreateMailboxes(t, u, "INBOX")
		imaptest.AppendAt(t, u, "INBOX", []byte(pathRaw(p)), time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC))
		users = append(users, u)
	}
	f := newFixture(t, users...)

	// The waiting group: Default with an account at the upgrade.
	def, err := f.store.GetGroupByName(f.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	early, err := f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: "early", PasswordHash: "h", GroupID: def.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateAccount(f.ctx, &store.Account{Kind: store.KindImport, Name: "early", OwnerID: &early.ID}); err != nil {
		t.Fatal(err)
	}
	storetest.Waiting(t, f.store, f.dbURL)
	if def, err = f.store.GetGroup(f.ctx, def.ID); err != nil || !def.Waiting() {
		t.Fatalf("Default after the upgrade: %+v %v", def, err)
	}
	off, err := f.store.CreateGroupWith(f.ctx, "off", false)
	if err != nil {
		t.Fatal(err)
	}
	on, err := f.store.CreateGroupWith(f.ctx, "on", true)
	if err != nil {
		t.Fatal(err)
	}

	// Two accounts per write path and group, each of its own user.
	n := 0
	owner := func(g *store.Group) *int64 {
		t.Helper()
		n++
		u, err := f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: fmt.Sprintf("u%d", n), PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		return &u.ID
	}
	smtpAccount := func(g *store.Group, name string) *store.Account {
		t.Helper()
		acc := &store.Account{Name: name, Enabled: true, OwnerID: owner(g)}
		if err := f.store.CreateSMTPAccount(f.ctx, acc, []string{fmt.Sprintf("%s-%d@archive.test", name, n)}); err != nil {
			t.Fatal(err)
		}
		return acc
	}
	fill := func(acc *store.Account, path string, keepRunning bool) {
		t.Helper()
		fl := &store.Fill{AccountID: acc.ID, Host: f.host, Port: f.port, TLSMode: store.TLSModeNone, Username: path + "@example.com"}
		if keepRunning {
			fl.KeepRunning = true
		} else {
			fl.Cutoff = &fillCutoff
		}
		seal := func(id int64) ([]byte, error) { return archive.SealFillPassword(f.sealer, id, "secret") }
		if err := f.store.CreateFill(f.ctx, fl, seal); err != nil {
			t.Fatal(err)
		}
		got, err := f.filler().Run(f.ctx, fl.ID)
		if err != nil {
			t.Fatal(err)
		}
		if c := folderOf(got, "INBOX").Counts; c.Imported != 1 {
			t.Fatalf("%s into %s: %+v", path, acc.Name, c)
		}
	}
	write := map[string]func(g *store.Group, name string) *store.Account{
		"sync": func(g *store.Group, name string) *store.Account {
			acc := &store.Account{Name: name, Host: f.host, Port: f.port, TLSMode: store.TLSModeNone,
				Username: "sync@example.com", Enabled: true, OwnerID: owner(g)}
			seal := func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "secret") }
			if err := f.store.CreateAccountSealed(f.ctx, acc, seal); err != nil {
				t.Fatal(err)
			}
			if r := f.syncer.SyncAccount(f.ctx, acc); r.Err != nil || r.New != 1 {
				t.Fatalf("sync %s: %+v", name, r)
			}
			return acc
		},
		"fill": func(g *store.Group, name string) *store.Account {
			acc := smtpAccount(g, name)
			fill(acc, "fill", false)
			return acc
		},
		"recurring": func(g *store.Group, name string) *store.Account {
			acc := smtpAccount(g, name)
			fill(acc, "recurring", true)
			return acc
		},
		"import": func(g *store.Group, name string) *store.Account {
			acc := &store.Account{Kind: store.KindImport, Name: name, OwnerID: owner(g)}
			if err := f.store.CreateAccount(f.ctx, acc); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			writeEML(t, dir, map[string]string{"export/1.eml": pathRaw("import")}, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			folders, _, err := archive.ImportFolders("eml", dir, "")
			if err != nil {
				t.Fatal(err)
			}
			im := &archive.Importer{Store: f.store, Blobs: f.blobs, Logger: quiet}
			if res, err := im.Import(f.ctx, acc, folders); err != nil || res.Total().New != 1 {
				t.Fatalf("import %s: %v %+v", name, err, res)
			}
			return acc
		},
		"journal": func(g *store.Group, name string) *store.Account {
			acc := smtpAccount(g, name)
			imp := &store.SMTPImport{AccountID: acc.ID, Label: "piler", Format: "eml", Source: "/import/piler"}
			if err := f.store.CreateSMTPImport(f.ctx, imp); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			writeEML(t, dir, map[string]string{"1.eml": pathRaw("journal")}, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			folders, _, err := archive.JournalImportFolders("eml", dir)
			if err != nil {
				t.Fatal(err)
			}
			im := &archive.Importer{Store: f.store, Blobs: f.blobs, Logger: quiet}
			if res, err := im.ImportJournal(f.ctx, acc, imp, folders); err != nil || res.Total().New != 1 {
				t.Fatalf("journal import %s: %v %+v", name, err, res)
			}
			return acc
		},
	}

	for _, path := range paths {
		sha := shaOf([]byte(pathRaw(path)))
		for _, tc := range []struct {
			setting string
			g       *store.Group
			copies  int
		}{{"off", off, 2}, {"on", on, 1}, {"waiting", def, 1}} {
			var stores []int64
			for i := range 2 {
				acc := write[path](tc.g, fmt.Sprintf("%s-%s-%d", path, tc.setting, i))
				s, err := f.store.AccountStoreID(f.ctx, acc.ID)
				if err != nil {
					t.Fatal(err)
				}
				stores = append(stores, s)
			}
			keys, err := f.store.MessageCopies(f.ctx, sha)
			if err != nil {
				t.Fatal(err)
			}
			rows, files := 0, 0
			for _, k := range keys {
				if slices.Contains(stores, k.Store) {
					rows++
				}
			}
			slices.Sort(stores)
			distinct := slices.Compact(slices.Clone(stores))
			for _, s := range distinct {
				if f.blobs.ExistsIn(s, sha) {
					files++
				}
			}
			if rows != tc.copies || files != tc.copies || len(distinct) != tc.copies {
				t.Errorf("%s, group %s: %d rows and %d files in stores %v, want %d", path, tc.setting, rows, files, stores, tc.copies)
			}
		}
		if f.blobs.ExistsIn(store.LegacyStore, sha) {
			t.Errorf("%s: a file in the legacy store 0", path)
		}
	}
	if shared, err := f.store.StoreSharing(f.ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %+v %v, want none", shared, err)
	}
	if def, err = f.store.GetGroup(f.ctx, def.ID); err != nil || !def.Waiting() {
		t.Errorf("Default after the entries: %+v %v", def, err)
	}
}
