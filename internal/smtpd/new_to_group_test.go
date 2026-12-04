package smtpd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// The work of a delivery per message store (#35, part 2): a recipient
// whose store does not hold the message gets the parsed fields and its
// own copy of the file, with its temporary file synchronized; when every
// recipient's store holds it, nothing is parsed or synchronized. Accounts
// of a group that deduplicates share the group's store; every other
// account has its own.
func TestReceiveNewToStore(t *testing.T) {
	type got struct {
		account    int64
		known      bool
		subject    string
		attachment bool
	}
	var (
		mu    sync.Mutex
		metas []got
		files = map[int64]int64{} // account → store of its file
	)
	f := newFixture(t, func(s *Server) {
		s.receive = func(ctx context.Context, account int64, meta store.MessageMeta, env store.Envelope, fileExists func() bool) (store.ReceiveResult, error) {
			mu.Lock()
			metas = append(metas, got{account, meta.Known, meta.Subject, meta.HasAttachment})
			if meta.Lookup != nil {
				files[account] = meta.Lookup.Row
			}
			mu.Unlock()
			return s.Store.ReceiveMessage(ctx, account, meta, env, fileExists)
		}
	})
	ctx := context.Background()
	inGroup := func(g *store.Group, name string) *store.Account {
		t.Helper()
		u, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		a := &store.Account{Name: name, Enabled: true, OwnerID: &u.ID}
		if err := f.st.CreateSMTPAccount(ctx, a, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		return a
	}
	shared, err := f.st.CreateGroupWith(ctx, "shared", true)
	if err != nil {
		t.Fatal(err)
	}
	separate, err := f.st.CreateGroupWith(ctx, "separate", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, carol := inGroup(shared, "bob"), inGroup(shared, "carol")
	dave := inGroup(separate, "dave")
	storeOf := func(a *store.Account) int64 {
		t.Helper()
		id, err := f.st.AccountStoreID(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if storeOf(bob) != storeOf(carol) || storeOf(dave) == storeOf(f.journal) || storeOf(bob) == storeOf(dave) {
		t.Fatalf("stores: bob %d carol %d dave %d journal %d", storeOf(bob), storeOf(carol), storeOf(dave), storeOf(f.journal))
	}
	var synced atomic.Int64 // temporary files synchronized
	f.srv.Blobs.OnTempSync(func(string) { synced.Add(1) })

	const raw = "From: sender@example.com\r\nTo: alice@example.com\r\nSubject: Foerderbescheid\r\n" +
		"Message-ID: <grant@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nDer Bescheid liegt bei.\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"Bescheid.pdf\"\r\n\r\nJVBE\r\n--b--\r\n"
	sum := sha256.Sum256([]byte(raw))
	sha := hex.EncodeToString(sum[:])
	parsed := func(account int64, known bool) got { return got{account, known, "Foerderbescheid", true} }
	unparsed := func(account int64) got { return got{account: account, known: true} }
	for _, step := range []struct {
		name   string
		rcpts  []string
		want   []got
		synced int64
	}{
		{"new to the archive", []string{"bob@archive.test"}, []got{parsed(bob.ID, false)}, 1},
		{"another account of the deduplicating group", []string{"carol@archive.test"}, []got{unparsed(carol.ID)}, 0},
		{"an account of a group that keeps storage separate", []string{"dave@archive.test"}, []got{parsed(dave.ID, false)}, 1},
		{"an account without a group, with a known one", []string{"archive@archive.test", "carol@archive.test"},
			[]got{parsed(f.journal.ID, false), parsed(carol.ID, true)}, 1},
		{"two accounts whose stores hold it", []string{"dave@archive.test", "bob@archive.test"}, []got{unparsed(dave.ID), unparsed(bob.ID)}, 0},
	} {
		if err := f.send("sender@example.com", step.rcpts, raw); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		mu.Lock()
		have := metas
		metas = nil
		mu.Unlock()
		slices.SortFunc(have, func(a, b got) int { return int(a.account - b.account) })
		slices.SortFunc(step.want, func(a, b got) int { return int(a.account - b.account) })
		if !slices.Equal(have, step.want) {
			t.Errorf("%s: saves %+v, want %+v", step.name, have, step.want)
		}
		// A temporary file is synchronized for each store new to the
		// message.
		if n := synced.Swap(0); n != step.synced {
			t.Errorf("%s: temporary files synchronized %d times, want %d", step.name, n, step.synced)
		}
	}
	// Each account's row and file are in its own store's tree.
	for _, a := range []*store.Account{bob, carol, dave, f.journal} {
		if files[a.ID] != storeOf(a) || !f.srv.Blobs.ExistsIn(storeOf(a), sha) {
			t.Errorf("%s: file in store %d, account's store %d", a.Name, files[a.ID], storeOf(a))
		}
	}
	if f.srv.Blobs.ExistsIn(store.LegacyStore, sha) {
		t.Error("a file in the legacy store 0")
	}
	// Deliveries to accounts of one group and of two groups share nothing
	// across groups (#42, Done-when 1).
	if shared, err := f.st.StoreSharing(ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %v %v, want none", shared, err)
	}
}

// TestReceiveMoveDuringDelivery: the journal account (its own store) moves
// to bob's deduplicating group after the delivery's lookup and before its
// save. A move never changes an account's store in part 2 (#35): the
// delivery is stored in the journal's own store, without a refusal, and
// the account keeps that store.
func TestReceiveMoveDuringDelivery(t *testing.T) {
	type got struct {
		account int64
		subject string
		err     error
	}
	var (
		mu    sync.Mutex
		saves []got
	)
	f := newFixture(t, func(s *Server) {
		s.receive = func(ctx context.Context, account int64, meta store.MessageMeta, env store.Envelope, fileExists func() bool) (store.ReceiveResult, error) {
			res, err := s.Store.ReceiveMessage(ctx, account, meta, env, fileExists)
			mu.Lock()
			saves = append(saves, got{account, meta.Subject, err})
			mu.Unlock()
			return res, err
		}
	})
	ctx := context.Background()
	g, err := f.st.CreateGroupWith(ctx, "group-bob", true)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: "bob", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	own, err := f.st.AccountStoreID(ctx, f.journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	const raw = "From: sender@example.com\r\nTo: alice@example.com\r\nSubject: Foerderbescheid\r\n" +
		"Message-ID: <moved@example.com>\r\n\r\nDer Bescheid liegt bei.\r\n"
	sum := sha256.Sum256([]byte(raw))
	sha := hex.EncodeToString(sum[:])

	var once sync.Once
	var moveErr error
	f.srv.Blobs.OnTempSync(func(string) {
		once.Do(func() {
			a, err := f.st.GetAccount(ctx, f.journal.ID)
			if err == nil {
				err = f.st.SetAccountOwner(ctx, a.Ref(), bob.ID, true)
			}
			moveErr = err
		})
	})
	t.Cleanup(func() { f.srv.Blobs.OnTempSync(nil) })
	if err := f.send("sender@example.com", []string{"archive@archive.test"}, raw); err != nil {
		t.Fatalf("delivery during the move: %v", err)
	}
	if moveErr != nil {
		t.Fatal(moveErr)
	}
	if a, err := f.st.GetAccount(ctx, f.journal.ID); err != nil || a.OwnerID == nil || *a.OwnerID != bob.ID {
		t.Fatalf("not moved: %+v %v", a, err)
	}
	if now, err := f.st.AccountStoreID(ctx, f.journal.ID); err != nil || now != own {
		t.Fatalf("store after the move %d (%v), want %d", now, err, own)
	}
	folder, err := f.st.GetOrCreateFolder(ctx, f.journal.ID, store.SMTPFolder)
	if err != nil {
		t.Fatal(err)
	}
	if there, err := f.st.LocationInFolder(ctx, folder.ID, sha); err != nil || !there || !f.srv.Blobs.ExistsIn(own, sha) {
		t.Fatalf("not stored in the account's store: %v %v", there, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(saves) != 1 || saves[0].err != nil || saves[0].subject != "Foerderbescheid" {
		t.Errorf("saves %+v, want one, parsed", saves)
	}
}

// TestReceivePerSetting: one delivery to two accounts of a group that
// does not deduplicate stores two rows and two files, one in each
// account's store; to two accounts of a group that deduplicates, and of a
// group that waits for its choice after the upgrade, one row and one
// file in the group's store (#42, Done-when 3 and 4, for SMTP delivery;
// the other write paths: TestWritePathsPerSetting in internal/archive).
// Counter-proof: have account_store_for give every account its own store
// (IF false), and the deduplicating and the waiting group store two rows
// and two files.
func TestReceivePerSetting(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	// Default waits: the journal account of its user was there at the
	// upgrade.
	storetest.Waiting(t, f.st, f.dbURL)
	def, err := f.st.GetGroupByName(ctx, "Default")
	if err != nil || !def.Waiting() {
		t.Fatalf("Default after the upgrade: %+v %v", def, err)
	}
	off, err := f.st.CreateGroupWith(ctx, "off", false)
	if err != nil {
		t.Fatal(err)
	}
	on, err := f.st.CreateGroupWith(ctx, "on", true)
	if err != nil {
		t.Fatal(err)
	}
	inGroup := func(g *store.Group, name string) *store.Account {
		t.Helper()
		u, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		a := &store.Account{Name: name, Enabled: true, OwnerID: &u.ID}
		if err := f.st.CreateSMTPAccount(ctx, a, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		return a
	}
	groups := []struct {
		setting  string
		accounts []*store.Account
		copies   int
	}{
		{"off", []*store.Account{inGroup(off, "otto"), inGroup(off, "olga")}, 2},
		{"on", []*store.Account{inGroup(on, "anna"), inGroup(on, "arne")}, 1},
		{"waiting", []*store.Account{f.journal, f.account("wera", "wera@archive.test")}, 1},
	}
	const raw = "From: sender@example.com\r\nTo: alice@example.com\r\nSubject: Je Einstellung\r\n" +
		"Message-ID: <setting@example.com>\r\n\r\nEinmal je Gruppe mit Deduplizierung.\r\n"
	sum := sha256.Sum256([]byte(raw))
	sha := hex.EncodeToString(sum[:])
	rcpts := []string{"otto@archive.test", "olga@archive.test", "anna@archive.test", "arne@archive.test",
		"archive@archive.test", "wera@archive.test"}
	if err := f.send("sender@example.com", rcpts, raw); err != nil {
		t.Fatal(err)
	}
	keys, err := f.st.MessageCopies(ctx, sha)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		var stores []int64
		for _, a := range g.accounts {
			s, err := f.st.AccountStoreID(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(stores, s) {
				stores = append(stores, s)
			}
		}
		rows, files := 0, 0
		for _, k := range keys {
			if slices.Contains(stores, k.Store) {
				rows++
			}
		}
		for _, s := range stores {
			if f.srv.Blobs.ExistsIn(s, sha) {
				files++
			}
		}
		if len(stores) != g.copies || rows != g.copies || files != g.copies {
			t.Errorf("group %s: %d rows and %d files in stores %v, want %d", g.setting, rows, files, stores, g.copies)
		}
	}
	if len(keys) != 4 || f.srv.Blobs.ExistsIn(store.LegacyStore, sha) {
		t.Errorf("copies %v, want 4 and no file in the legacy store", keys)
	}
	if shared, err := f.st.StoreSharing(ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %v %v, want none", shared, err)
	}
}
