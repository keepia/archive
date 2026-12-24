package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestScopePredicateComplete (#128, plan 2.7 item 2): every copy of the
// scope's location predicate in internal/store/queries carries the address
// arm in its canonical form, on the same line, after scope_folder_granted:
//
//	(<f>.account_id = ANY (scope_all_folder_accounts)
//	 OR scope_folder_granted(<f>.account_id, <f>.id, …)
//	 OR <f>.account_id = ANY (scope_address_accounts)
//	    AND scope_address_granted(<l>.id, <f>.account_id, <the four arrays>))
//
// where <l> is the location joined to the folder <f> in that sub-select
// (the nearest "JOIN folders <f> ON <f>.id = <l>.folder_id" above). Only
// ListFolderCounts, which counts per folder, is exempt: an address
// account gets no folder there (AddressFolderCounts counts it). Every call
// of scope_address_granted is such an arm or in a query of the allow list.
//
// It also names the copies whose mutation no functional test can see, and
// fails if one of them is gone, so that the list cannot rot:
//   - the copies-collapse arms of SearchMessages, SearchThreads (twice) and
//     CountThreadMatches ("store_id <"): they only choose which store's row
//     stands for a message; the outer predicate still decides;
//   - the gone arms (g, p; "kind = 'imap'"): a journal location never
//     passes them, with or without the address arm;
//   - the attachment arms inside search.sql (af): the outer location
//     EXISTS masks them (attachments.sql is tested directly,
//     TestAddressAttachmentQueries);
//   - the two in ListLocations: the one that finds the locations and the
//     one on the rows read hide each other's loss; without both,
//     TestAddressLocationsOnlyGranted fails;
//   - the six gobd.sql copies: GoBD scopes never hold address accounts.
//
// Counter-proofs: (a) delete the address arm of one gone copy of
// SearchMessages: fails naming search.sql, the query and the line; (b) use
// p.id instead of g.id in one gone copy: fails (wrong location alias); (c)
// add a scope_address_granted call to an unlisted query: fails; (d) delete
// the arm in GetMessageSummary: fails (also TestAddressScopeExact).
func TestScopePredicateComplete(t *testing.T) {
	arr := func(style, name, typ string) string {
		if style == "sqlc" {
			return regexp.QuoteMeta("sqlc.arg(" + name + ")::" + typ + "[]")
		}
		return regexp.QuoteMeta("@" + name + "::" + typ + "[]")
	}
	canonical := map[string]*regexp.Regexp{}
	for _, style := range []string{"sqlc", "at"} {
		canonical[style] = regexp.MustCompile(`\((\w+)\.account_id = ANY \(` + arr(style, "scope_all_folder_accounts", "bigint") + `\)` +
			` OR scope_folder_granted\((\w+)\.account_id, (\w+)\.id, ` + arr(style, "scope_folder_accounts", "bigint") + `, ` + arr(style, "scope_folders", "bigint") + `\)` +
			` OR (\w+)\.account_id = ANY \(` + arr(style, "scope_address_accounts", "bigint") + `\)` +
			` AND scope_address_granted\((\w+)\.id, (\w+)\.account_id, ` + arr(style, "scope_address_accounts", "bigint") + `, ` +
			arr(style, "scope_address_keys", "text") + `, ` + arr(style, "scope_address_from", "timestamptz") + `, ` + arr(style, "scope_address_until", "timestamptz") + `\)\)`)
	}
	allowed := []string{"AddressMatches", "AddressFolderCounts"}
	unobservable := map[string]int{"copies-collapse": 0, "gone": 0, "attachment": 0, "locations": 0, "gobd": 0}

	paths, err := filepath.Glob("queries/*.sql")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	arms := 0
	for _, p := range paths {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(src), "\n")
		query, start := "", 0
		for i, line := range lines {
			if m := regexp.MustCompile(`^-- name: (\w+)`).FindStringSubmatch(line); m != nil {
				query, start = m[1], i
			}
			where := filepath.Base(p) + ":" + query + ":" + strconv.Itoa(i+1)
			code, _, _ := strings.Cut(line, "--")
			folder := strings.Contains(code, "scope_folder_granted(")
			address := strings.Contains(code, "scope_address_granted(")
			if !folder && !address {
				continue
			}
			if folder && query == "ListFolderCounts" {
				if address {
					t.Errorf("%s: ListFolderCounts names scope_address_granted", where)
				}
				continue
			}
			if !folder {
				if !slices.Contains(allowed, query) {
					t.Errorf("%s: scope_address_granted outside a location predicate, in a query not on the allow list", where)
				}
				continue
			}
			style := "at"
			if strings.Contains(code, "sqlc.arg(scope_folder_accounts)") {
				style = "sqlc"
			}
			m := canonical[style].FindStringSubmatch(code)
			if m == nil {
				t.Errorf("%s: the location predicate lacks the address arm in its canonical form", where)
				continue
			}
			f := m[1]
			if m[2] != f || m[3] != f || m[4] != f || m[6] != f {
				t.Errorf("%s: the predicate mixes folder aliases %q", where, m[1:])
				continue
			}
			loc := ""
			join := regexp.MustCompile(`JOIN folders ` + f + ` ON ` + f + `\.id = (\w+)\.folder_id`)
			for j := i; j >= start; j-- {
				if jm := join.FindStringSubmatch(lines[j]); jm != nil {
					loc = jm[1]
					break
				}
			}
			if loc == "" || m[5] != loc {
				t.Errorf("%s: the address arm checks location %q, but folder %s belongs to location %q", where, m[5], f, loc)
				continue
			}
			arms++
			switch {
			case filepath.Base(p) == "gobd.sql":
				unobservable["gobd"]++
			case query == "ListLocations":
				unobservable["locations"]++
			case filepath.Base(p) == "search.sql" && (f == "gf" || f == "pf"):
				unobservable["gone"]++
			case filepath.Base(p) == "search.sql" && f == "af":
				unobservable["attachment"]++
			case filepath.Base(p) == "search.sql" && i > 1 && regexp.MustCompile(`\.store_id < \w\.store_id`).MatchString(lines[i-2]+lines[i-1]):
				unobservable["copies-collapse"]++
			}
		}
	}
	// The copies no functional test can observe, by kind; fewer means one
	// is gone (or no longer recognised) and the list needs a look.
	for kind, want := range map[string]int{"copies-collapse": 4, "gone": 12, "attachment": 4, "locations": 2, "gobd": 6} {
		if unobservable[kind] != want {
			t.Errorf("%d %s copies, want %d: update the list of copies no functional test observes", unobservable[kind], kind, want)
		}
	}
	// search.sql 28, conversations.sql 1, attachments.sql 2, audit.sql 1,
	// gobd.sql 6, annotations.sql 1.
	if arms != 39 {
		t.Errorf("%d location predicates with the address arm, want 39", arms)
	}
}
