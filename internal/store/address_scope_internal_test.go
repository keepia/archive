package store

import (
	"slices"
	"testing"
	"time"
)

// TestScopeAddressAccountFolders (#128, plan 2.7 item 5; no database):
// folderParams lists an address account in neither folder list, and
// addressParams lists its entries as parallel arrays; Restrict, Only,
// Named, Shared and Own keep its folders empty (never nil, which would
// mean all folders) and keep its entries; an address account whose
// folders are nil still stays out of the folder lists. Counter-proof: drop
// the ByAddress skips in folderParams: k lands in scope_all_folder_accounts
// and the test fails.
func TestScopeAddressAccountFolders(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	j := ScopeAccount{ID: 7, Name: "j", Owner: "o", OwnerID: 2, Kind: KindSMTP, Folders: []int64{},
		Addresses: []ScopeAddress{{ID: 1, Address: "alice@ex.com", From: from, Until: until}, {ID: 2, Address: "info@ex.com", From: from, Until: until}}}
	own := ScopeAccount{ID: 9, Name: "mine", Owner: "alice", OwnerID: 3, Own: true}
	// k: an address account whose folders a bug left nil (all folders):
	// folderParams still lists it in neither list.
	k := ScopeAccount{ID: 8, Name: "k", Owner: "o", OwnerID: 2, Kind: KindSMTP,
		Addresses: []ScopeAddress{{ID: 3, Address: "alice@ex.com", From: from, Until: until}}}
	sc := Scope{Viewer: 3, Accounts: []ScopeAccount{own, j}}
	if all, folderAccounts, _ := (Scope{Viewer: 3, Accounts: []ScopeAccount{own, k}}).folderParams(); slices.Contains(all, 8) || slices.Contains(folderAccounts, 8) {
		t.Errorf("address account with nil folders in the folder lists: %v %v", all, folderAccounts)
	}

	check := func(what string, sc Scope, wantJ bool) {
		t.Helper()
		all, folderAccounts, folders := sc.folderParams()
		if slices.Contains(all, 7) || slices.Contains(folderAccounts, 7) || len(folders) != 0 {
			t.Errorf("%s: address account in the folder lists: %v %v %v", what, all, folderAccounts, folders)
		}
		a, ok := sc.Account(7)
		if ok != wantJ {
			t.Fatalf("%s: account held %v, want %v", what, ok, wantJ)
		}
		if !ok {
			return
		}
		if a.Folders == nil || len(a.Folders) != 0 || len(a.Addresses) != 2 {
			t.Errorf("%s: folders %#v, entries %d", what, a.Folders, len(a.Addresses))
		}
		p, err := (&Store{}).addressParams(sc)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(p.accounts, []int64{7, 7}) || !slices.Equal(p.keys, []string{"alice@ex.com", "info@ex.com"}) ||
			!p.from[0].Equal(from) || !p.until[1].Equal(until) || !slices.Equal(p.all, []string{"alice@ex.com", "info@ex.com"}) {
			t.Errorf("%s: address params %+v", what, p)
		}
	}
	check("scope", sc, true)
	check("Only", sc.Only(7), true)
	check("Named", sc.Named("o/j"), true)
	check("Shared", sc.Shared(), true)
	check("Own", sc.Own(), false)
	check("Restrict, no folders named", sc.Restrict(nil, nil, nil), true)
	check("Restrict, all folders", sc.Restrict(map[int64][]int64{7: nil, 9: nil}, nil, nil), true)
	check("Restrict, folders named", sc.Restrict(map[int64][]int64{7: {11, 12}}, nil, nil), true)
	if !sc.Only(7).onlyAddress() || sc.onlyAddress() || !sc.hasAddress() || sc.Own().hasAddress() {
		t.Error("onlyAddress or hasAddress wrong")
	}
	if all, _, _ := sc.folderParams(); !slices.Equal(all, []int64{9}) {
		t.Errorf("own account: %v", all)
	}
}
