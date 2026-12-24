package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// Access by address (pklnx/archivum#128, part 2). The owner of an smtp
// (journal) account lets a user of their customer group read the journal
// mail whose envelope names an address, as MAIL FROM or as a recipient,
// received inside a period of whole days in UTC (an entry). Such an
// account is in the reader's ViewerScope with Addresses set and no
// folders: its locations pass only the address arm of the location
// predicate (scope_address_granted, 00059). See
// docs/development/architecture.md, "Access by address".

// Limits on entries (plan section 5).
const (
	// MaxAddressAccessPerUser is how many entries one reader may hold on
	// one account.
	MaxAddressAccessPerUser = 100
	// MaxAddressAccessPerAccount is how many entries one account may have.
	MaxAddressAccessPerAccount = 10000
)

// Errors of access by address.
var (
	ErrAccessNotSMTP   = errors.New("access by address exists only for smtp accounts")
	ErrAccessRemoved   = errors.New("the account is removed and gives no new access")
	ErrAccessOwner     = errors.New("the owner already sees the account")
	ErrAccessAuditor   = errors.New("auditors cannot get access by address")
	ErrAccessReceiving = errors.New("the journal copies are delivered to this address; it cannot be given")
	ErrAccessOverlap   = errors.New("this user already has this address in that period")
	ErrAccessLimit     = errors.New("too many addresses: at most 100 per user and 10,000 per account")
	ErrAccessWiden     = errors.New("removed account: a period can only be narrowed")
	// ErrAccessAddress and ErrAccessDay are invalid input (400).
	ErrAccessAddress = errors.New("invalid address: one address such as anna@example.com, printable ASCII")
	ErrAccessDay     = errors.New("invalid day: YYYY-MM-DD, a day in UTC")
	ErrAccessPeriod  = errors.New("the last day must not be before the first")
)

// ScopeAddress is one entry of an address account in a scope.
type ScopeAddress struct {
	ID      int64
	Address string
	// From and Until are the entry's days as instants: mail received in
	// [From, Until). An open end is 9999-12-31 00:00 UTC.
	From, Until time.Time
	// FromDay and UntilDay are the days (YYYY-MM-DD); UntilDay "" is open.
	FromDay, UntilDay string
	// Shared: another reader holds the address in an overlapping period.
	Shared bool
	// Sealed: the account's content encryption is not off, so its
	// envelopes may be sealed and the address is matched by its tags.
	Sealed bool
}

// NormalizeAddress is the one normalisation of an address, for entries
// and for envelope keys alike: ASCII white space trimmed at both ends and
// A to Z lower-cased; every other byte is kept, so that Go and PostgreSQL
// agree and a non-ASCII address never equals an ASCII one.
func NormalizeAddress(a string) string {
	return asciiLower(strings.Trim(a, " \t\r\n\v\f"))
}

var (
	accessAddressForm = regexp.MustCompile(`^[!-~]{1,64}@[!-~]{1,253}$`)
	// journalAddressForm is the local part of a generated journal address
	// (auth.NewJournalAddressSecret): journal- and 52 characters of
	// lower-case base32.
	journalAddressForm = regexp.MustCompile(`^journal-[a-z2-7]{52}@`)
	accessDayForm      = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// ValidateAccessAddress normalises an entry's address and checks its
// form: printable ASCII, exactly one @, a local part of 1 to 64 and a
// domain of 1 to 253 characters, none of <>",;\ (the CHECK of 00059).
func ValidateAccessAddress(a string) (string, error) {
	a = NormalizeAddress(a)
	if !accessAddressForm.MatchString(a) || strings.Count(a, "@") != 1 || strings.ContainsAny(a, `<>",;\`) {
		return "", ErrAccessAddress
	}
	return a, nil
}

// ParseAccessDay checks a day: exactly YYYY-MM-DD and a date that exists.
// Instants and other forms are refused.
func ParseAccessDay(day string) (string, error) {
	if !accessDayForm.MatchString(day) {
		return "", ErrAccessDay
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return "", ErrAccessDay
	}
	return day, nil
}

// ParseAccessPeriod checks a period: from required, until "" for an open
// end, until not before from. YYYY-MM-DD compares as text in day order.
func ParseAccessPeriod(from, until string) (string, string, error) {
	f, err := ParseAccessDay(from)
	if err != nil {
		return "", "", err
	}
	if until == "" {
		return f, "", nil
	}
	u, err := ParseAccessDay(until)
	if err != nil {
		return "", "", err
	}
	if u < f {
		return "", "", ErrAccessPeriod
	}
	return f, u, nil
}

// AddressAccess is one entry as the owner, an admin or the command line
// see it.
type AddressAccess struct {
	ID        int64
	AccountID int64
	// Account and Owner name the account (ListReaderAddressAccess only).
	Account, Owner string
	UserID         int64
	User           string
	Address        string
	// From and Until are days (YYYY-MM-DD); Until "" is open.
	From, Until string
	Source      string
	// Shared: another reader holds the address in an overlapping period.
	Shared    bool
	CreatedAt time.Time
}

// addressAccounts loads the entries of the scope's address accounts.
// Every such account gets Addresses (possibly empty: it then grants
// nothing) and an empty, non-nil folder list, so any path that ignored
// Addresses would match no folder instead of all of them.
func addressAccounts(ctx context.Context, q *db.Queries, sc *Scope, byAddress map[int64]bool) error {
	if len(byAddress) == 0 {
		return nil
	}
	rows, err := q.ListUserAddressAccess(ctx, sc.Viewer)
	if err != nil {
		return err
	}
	entries := map[int64][]ScopeAddress{}
	for _, r := range rows {
		entries[r.AccountID] = append(entries[r.AccountID], ScopeAddress{
			ID: r.ID, Address: r.Address, From: r.FromAt, Until: r.UntilAt, FromDay: r.ValidFrom, UntilDay: r.ValidUntil,
			Shared: r.Shared, Sealed: r.Sealed,
		})
	}
	for i := range sc.Accounts {
		a := &sc.Accounts[i]
		if !byAddress[a.ID] {
			continue
		}
		a.Folders = []int64{}
		a.Addresses = entries[a.ID]
		if a.Addresses == nil {
			a.Addresses = []ScopeAddress{}
		}
	}
	return nil
}

// ByAddress reports whether the account is read only through access by
// address.
func (a ScopeAccount) ByAddress() bool { return a.Addresses != nil }

// onlyAddress reports whether the scope holds accounts and all of them
// are address accounts.
func (sc Scope) onlyAddress() bool {
	return len(sc.Accounts) > 0 && !slices.ContainsFunc(sc.Accounts, func(a ScopeAccount) bool { return !a.ByAddress() })
}

// hasAddress reports whether the scope holds an address account.
func (sc Scope) hasAddress() bool {
	return slices.ContainsFunc(sc.Accounts, ScopeAccount.ByAddress)
}

// addrParams are the parameters of the address arm: parallel arrays, one
// element per (entry, key), and every key once (for the GIN lookups).
// Never nil: a NULL would match nothing too, but empty arrays keep that
// obvious.
type addrParams struct {
	accounts    []int64
	keys        []string
	from, until []time.Time
	all         []string
}

// addressParams returns the address arm's parameters of the scope: per
// entry its address and, if the account's envelopes may be sealed, its
// tag under every open content key (as messageIDTags). Without open keys
// a scope with such an account fails (contentcrypt.ErrKeysNotOpen): never
// a silently partial list.
func (s *Store) addressParams(sc Scope) (addrParams, error) {
	return addressParamsWith(sc, func() *contentcrypt.Keys { return s.keysWith(0) })
}

// addressParamsWith is addressParams with the content keys open returns,
// asked for only when an account's envelopes may be sealed.
func addressParamsWith(sc Scope, open func() *contentcrypt.Keys) (addrParams, error) {
	p := addrParams{accounts: []int64{}, keys: []string{}, from: []time.Time{}, until: []time.Time{}, all: []string{}}
	var keys *contentcrypt.Keys
	var kids []uint16
	for _, a := range sc.Accounts {
		for _, e := range a.Addresses {
			add := func(k string) {
				p.accounts = append(p.accounts, a.ID)
				p.keys = append(p.keys, k)
				p.from = append(p.from, e.From)
				p.until = append(p.until, e.Until)
				p.all = append(p.all, k)
			}
			add(e.Address)
			if !e.Sealed {
				continue
			}
			if keys == nil {
				keys = open()
				kids = keys.IDs()
			}
			if len(kids) == 0 {
				return addrParams{}, fmt.Errorf("access by address on encrypted account %d: %w", a.ID, contentcrypt.ErrKeysNotOpen)
			}
			for _, id := range kids {
				x, err := keys.Indexer(id)
				if err != nil {
					return addrParams{}, err
				}
				add(x.AddressTag(e.Address))
			}
		}
	}
	slices.Sort(p.all)
	p.all = slices.Compact(p.all)
	return p, nil
}

// maxAddressMatches is how many messages AddressMatches may find for a
// search of a scope of only address accounts to take them as a list; with
// more, it walks as for every other scope. A variable for tests.
var maxAddressMatches = 20000

// addressPathHook, when set by a test, learns which path a search of a
// scope with address accounts took: narrowed to AddressMatches or not.
var addressPathHook func(narrowed bool)

// addressNarrow fills the address parameters of a search and, for a scope
// of only address accounts, the visible hashes AddressMatches finds
// (address_narrow), unless there are more than maxAddressMatches.
func (s *Store) addressNarrow(ctx context.Context, sc Scope, p *db.SearchMessagesParams) error {
	ap, err := s.addressParams(sc)
	if err != nil {
		return err
	}
	p.ScopeAddressAccounts, p.ScopeAddressKeys, p.ScopeAddressFrom, p.ScopeAddressUntil = ap.accounts, ap.keys, ap.from, ap.until
	if !sc.hasAddress() {
		return nil
	}
	narrowed := false
	if sc.onlyAddress() {
		shas, err := s.q.AddressMatches(ctx, db.AddressMatchesParams{
			AllKeys: ap.all, ScopeAddressAccounts: ap.accounts, ScopeAddressKeys: ap.keys,
			ScopeAddressFrom: ap.from, ScopeAddressUntil: ap.until, RowLimit: int32(maxAddressMatches) + 1, //nolint:gosec // small
		})
		if err != nil {
			return err
		}
		if len(shas) <= maxAddressMatches {
			narrowed = true
			p.AddressNarrow, p.AddressShas = true, append([]string{}, shas...)
		}
	}
	if addressPathHook != nil {
		addressPathHook(narrowed)
	}
	return nil
}

// addressFolderCounts sets the journal folder of each address account of
// the scope, with the number of messages its entries open.
func (s *Store) addressFolderCounts(ctx context.Context, sc Scope, out []AccountFolders) error {
	if !sc.hasAddress() {
		return nil
	}
	ap, err := s.addressParams(sc)
	if err != nil {
		return err
	}
	rows, err := s.q.AddressFolderCounts(ctx, db.AddressFolderCountsParams{
		AllKeys: ap.all, Folder: SMTPFolder, ScopeAddressAccounts: ap.accounts, ScopeAddressKeys: ap.keys,
		ScopeAddressFrom: ap.from, ScopeAddressUntil: ap.until,
	})
	if err != nil {
		return err
	}
	counts := map[int64]int64{}
	for _, r := range rows {
		counts[r.AccountID] = r.Messages
	}
	for i := range out {
		a, ok := sc.Account(out[i].ID)
		if !ok || !a.ByAddress() {
			continue
		}
		// Only the journal folder, without sync times.
		out[i].Folders = []FolderCount{{Name: SMTPFolder, Messages: counts[a.ID]}}
	}
	return nil
}

// AddAddressAccess gives user access to the account's mail of address in
// the period [from, until] (days in UTC; until "" open). It is checked
// against ref like ShareAccount (ErrNotFound for a gone or foreign
// account, ErrAccessRemoved for a removed one, ErrStale), and refused
// with ErrNotFound for an unknown user, ErrShareOtherGroup for a user of
// another group, ErrAccessNotSMTP, ErrAccessOwner, ErrAccessAuditor,
// ErrAccessReceiving (an address the journal copies are delivered to, or a
// generated journal address), ErrAccessOverlap and ErrAccessLimit. All
// checks run under the account's lock (FOR UPDATE); the trigger of 00059
// locks the owner's and the user's rows FOR SHARE and checks again.
func (s *Store) AddAddressAccess(ctx context.Context, ref AccountRef, userID int64, address, from, until string) (AddressAccess, error) {
	address, err := ValidateAccessAddress(address)
	if err != nil {
		return AddressAccess{}, err
	}
	if from, until, err = ParseAccessPeriod(from, until); err != nil {
		return AddressAccess{}, err
	}
	var out AddressAccess
	err = s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockAccountKeepRemoved(ctx, q, ref)
		if err != nil {
			return err
		}
		switch {
		case r.OwnerID == nil:
			return ErrNotFound
		case AccountKind(r.Kind) != KindSMTP:
			return ErrAccessNotSMTP
		case r.RemovedAt != nil:
			return ErrAccessRemoved
		case *r.OwnerID == userID:
			return ErrAccessOwner
		}
		// The creator too (created_by takes its row FOR KEY SHARE at the
		// insert), in the same statement and so in the users lock order.
		lockIDs := []int64{*r.OwnerID, userID}
		if by := actorID(ctx); by != nil {
			lockIDs = append(lockIDs, *by)
		}
		users, err := q.LockUserGroups(ctx, lockIDs)
		if err != nil {
			return err
		}
		groups := map[int64]int64{}
		auditor := false
		var userName string
		for _, u := range users {
			groups[u.ID] = u.GroupID
			auditor = auditor || u.ID == userID && u.IsAuditor
		}
		reader, ok := groups[userID]
		switch {
		case !ok:
			return ErrNotFound
		case reader != groups[*r.OwnerID]:
			return ErrShareOtherGroup
		case auditor:
			return ErrAccessAuditor
		}
		if err := checkReceiving(ctx, q, address); err != nil {
			return err
		}
		if err := checkOverlap(ctx, q, r.ID, userID, address, from, until, 0); err != nil {
			return err
		}
		n, err := q.CountAddressAccess(ctx, db.CountAddressAccessParams{AccountID: r.ID, UserID: userID})
		if err != nil {
			return err
		}
		if n.UserEntries >= MaxAddressAccessPerUser || n.AccountEntries >= MaxAddressAccessPerAccount {
			return ErrAccessLimit
		}
		id, err := q.InsertAddressAccess(ctx, db.InsertAddressAccessParams{
			AccountID: r.ID, UserID: userID, Address: address, ValidFrom: from, ValidUntil: nonEmpty(until), CreatedBy: actorID(ctx),
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" { // the user or the actor is gone
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		e, err := q.GetAddressAccess(ctx, id)
		if err != nil {
			return err
		}
		userName = e.UserName
		out = AddressAccess{ID: id, AccountID: r.ID, UserID: userID, User: userName, Address: address, From: from, Until: until, Source: e.Source}
		accessAudit(ctx, out)
		return nil
	})
	if err != nil {
		return AddressAccess{}, err
	}
	return out, nil
}

// checkReceiving refuses an address the journal copies are delivered to
// (an address of any smtp account) and a generated journal address.
func checkReceiving(ctx context.Context, q *db.Queries, address string) error {
	if journalAddressForm.MatchString(address) {
		return ErrAccessReceiving
	}
	receiving, err := q.AddressIsReceiving(ctx, address)
	if err != nil {
		return err
	}
	if receiving {
		return ErrAccessReceiving
	}
	return nil
}

// checkOverlap refuses a period that overlaps another entry of the same
// reader and address on the account.
func checkOverlap(ctx context.Context, q *db.Queries, account, user int64, address, from, until string, except int64) error {
	overlap, err := q.AddressAccessOverlap(ctx, db.AddressAccessOverlapParams{
		AccountID: account, UserID: user, Address: address, ExceptID: except, ValidFrom: from, ValidUntil: nonEmpty(until),
	})
	if err != nil {
		return err
	}
	if overlap {
		return ErrAccessOverlap
	}
	return nil
}

// accessAudit puts an entry into the pending audit entry's details: the
// reader, the address, the period (days; until null when open) and the
// entry's ID.
func accessAudit(ctx context.Context, a AddressAccess) {
	e := auditFrom(ctx)
	if e == nil {
		return
	}
	e.Detail("user", a.User)
	e.Detail("user_id", a.UserID)
	e.Detail("address", a.Address)
	e.Detail("from", a.From)
	e.Detail("until", dayOrNil(a.Until))
	e.Detail("entry", a.ID)
}

func dayOrNil(day string) any {
	if day == "" {
		return nil
	}
	return day
}

// lockAccessEntry locks an entry's account (removed ones too) and then the
// entry, the order AddAddressAccess takes: ErrNotFound if the entry is
// gone or, with owner non-nil, its account is not owner's.
func lockAccessEntry(ctx context.Context, q *db.Queries, id int64, owner *int64) (db.Account, db.GetAddressAccessRow, error) {
	account, err := q.AddressAccessAccount(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Account{}, db.GetAddressAccessRow{}, ErrNotFound
	}
	if err != nil {
		return db.Account{}, db.GetAddressAccessRow{}, err
	}
	r, err := q.LockAccount(ctx, account)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Account{}, db.GetAddressAccessRow{}, ErrNotFound
	}
	if err != nil {
		return db.Account{}, db.GetAddressAccessRow{}, err
	}
	if owner != nil && !sameOwner(r.OwnerID, owner) {
		return db.Account{}, db.GetAddressAccessRow{}, ErrNotFound
	}
	e, err := q.GetAddressAccess(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Account{}, db.GetAddressAccessRow{}, ErrNotFound
	}
	if err != nil {
		return db.Account{}, db.GetAddressAccessRow{}, err
	}
	if e.AccountID != r.ID { // entries never move; a guard all the same
		return db.Account{}, db.GetAddressAccessRow{}, ErrNotFound
	}
	return r, e, nil
}

// ChangeAddressAccess sets the period of an entry of an account of owner;
// only the owner changes a period, so the owner is required. ErrNotFound
// for an entry of another owner's account. On a removed account the period may only be
// narrowed (a later first day, an earlier last day, an open end closed):
// ErrAccessWiden otherwise. ErrAccessOverlap as AddAddressAccess.
func (s *Store) ChangeAddressAccess(ctx context.Context, id, owner int64, from, until string) (AddressAccess, error) {
	from, until, err := ParseAccessPeriod(from, until)
	if err != nil {
		return AddressAccess{}, err
	}
	var out AddressAccess
	err = s.inTx(ctx, func(q *db.Queries) error {
		r, e, err := lockAccessEntry(ctx, q, id, &owner)
		if err != nil {
			return err
		}
		if r.RemovedAt != nil && widens(e.ValidFrom, e.ValidUntil, from, until) {
			return ErrAccessWiden
		}
		if err := checkOverlap(ctx, q, r.ID, e.UserID, e.Address, from, until, id); err != nil {
			return err
		}
		if e.ValidFrom == from && e.ValidUntil == until {
			skipAudit(ctx)
		} else if err := one(q.UpdateAddressAccessPeriod(ctx, db.UpdateAddressAccessPeriodParams{ID: id, ValidFrom: from, ValidUntil: nonEmpty(until)})); err != nil {
			return err
		}
		out = AddressAccess{ID: id, AccountID: r.ID, UserID: e.UserID, User: e.UserName, Address: e.Address, From: from, Until: until, Source: e.Source}
		accessAudit(ctx, out)
		if a := auditFrom(ctx); a != nil {
			a.Detail("from_old", e.ValidFrom)
			a.Detail("until_old", dayOrNil(e.ValidUntil))
		}
		return nil
	})
	if err != nil {
		return AddressAccess{}, err
	}
	return out, nil
}

// widens reports whether the period [from, until] reaches beyond
// [oldFrom, oldUntil]; "" is an open end.
func widens(oldFrom, oldUntil, from, until string) bool {
	if from < oldFrom {
		return true
	}
	switch {
	case oldUntil == "":
		return false
	case until == "":
		return true
	default:
		return until > oldUntil
	}
}

// RemoveAddressAccess ends an entry at once: the reader's next request no
// longer sees its mail. owner nil removes an entry of any account (an
// admin, the command line); otherwise ErrNotFound for an entry of another
// owner's account. Removed accounts allow it too. reason (owner, admin or
// operator) goes into the audit entry.
func (s *Store) RemoveAddressAccess(ctx context.Context, id int64, owner *int64, reason string) (AddressAccess, error) {
	var out AddressAccess
	err := s.inTx(ctx, func(q *db.Queries) error {
		r, e, err := lockAccessEntry(ctx, q, id, owner)
		if err != nil {
			return err
		}
		if err := one(q.DeleteAddressAccess(ctx, id)); err != nil {
			return err
		}
		out = AddressAccess{ID: id, AccountID: r.ID, UserID: e.UserID, User: e.UserName, Address: e.Address, From: e.ValidFrom, Until: e.ValidUntil, Source: e.Source}
		accessAudit(ctx, out)
		if a := auditFrom(ctx); a != nil {
			a.Detail("reason", reason)
		}
		return nil
	})
	if err != nil {
		return AddressAccess{}, err
	}
	return out, nil
}

// GetAddressAccessEntry reads one entry with its account, for the callers
// that name it in their audit entry first. ErrNotFound if it is gone.
func (s *Store) GetAddressAccessEntry(ctx context.Context, id int64) (AddressAccess, error) {
	// A plain read, no lock: the callers only name the entry (the audit
	// target, the owner check); a change or removal locks the account and
	// then the entry itself (lockAccessEntry).
	e, err := s.qFor(ctx).ReadAddressAccess(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return AddressAccess{}, ErrNotFound
	}
	if err != nil {
		return AddressAccess{}, err
	}
	return AddressAccess{ID: e.ID, AccountID: e.AccountID, UserID: e.UserID, User: e.UserName, Address: e.Address, From: e.ValidFrom, Until: e.ValidUntil, Source: e.Source}, nil
}

// AccountAddressAccess lists the entries of the given accounts, by
// account ID: only readers in the owner's group.
func (s *Store) AccountAddressAccess(ctx context.Context, accountIDs []int64) (map[int64][]AddressAccess, error) {
	out := map[int64][]AddressAccess{}
	if len(accountIDs) == 0 {
		return out, nil
	}
	rows, err := s.q.ListAccountAddressAccess(ctx, accountIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.AccountID] = append(out[r.AccountID], AddressAccess{
			ID: r.ID, AccountID: r.AccountID, UserID: r.UserID, User: r.UserName, Address: r.Address,
			From: r.ValidFrom, Until: r.ValidUntil, Source: r.Source, Shared: r.Shared, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// ReaderAddressAccess lists the entries a user holds as reader, with the
// accounts' names and owners.
func (s *Store) ReaderAddressAccess(ctx context.Context, userID int64) ([]AddressAccess, error) {
	rows, err := s.q.ListReaderAddressAccess(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]AddressAccess, 0, len(rows))
	for _, r := range rows {
		out = append(out, AddressAccess{
			ID: r.ID, AccountID: r.AccountID, Account: r.Account, Owner: r.Owner, UserID: userID, Address: r.Address,
			From: r.ValidFrom, Until: r.ValidUntil, Source: r.Source, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// EndedAddressAccess is one entry that a group change or an account move
// ended (the triggers of 00059).
type EndedAddressAccess struct {
	Entry   int64  `json:"entry"`
	Account string `json:"account"`
	Owner   string `json:"owner"`
	User    string `json:"user"`
	Address string `json:"address"`
}

// DetailAddressAccessEnded is the detail of user.group_change and
// account.move that lists the entries the change ended.
const DetailAddressAccessEnded = "address_access_ended"

// addressAccessEndedActions are the audited changes whose transaction may
// end entries through the triggers of 00059.
var addressAccessEndedActions = []string{"user.group_change", "account.move"}

// addressAccessEndedDetail puts the entries the triggers of 00059 ended
// in this transaction into the pending audit entry of a group change or
// an account move, just before it is written; none ended, no detail (the
// entry stays as it was before access by address).
// The store's group change and account move stay as they are; the
// database ends the entries in the same statement that changes the group
// or the owner.
func addressAccessEndedDetail(ctx context.Context, q *db.Queries, e *AuditEntry) error {
	if e == nil || !slices.Contains(addressAccessEndedActions, e.Action) {
		return nil
	}
	raw, err := q.AddressAccessEnded(ctx)
	if err != nil {
		return err
	}
	if raw == "" {
		return nil
	}
	var ended []EndedAddressAccess
	if err := json.Unmarshal([]byte(raw), &ended); err != nil {
		return fmt.Errorf("ended access by address: %w", err)
	}
	if len(ended) > 0 {
		e.Detail(DetailAddressAccessEnded, ended)
	}
	return nil
}

// AddressAccessEnded returns the entries an audited group change or
// account move ended, from its audit entry's details (nil if none).
func AddressAccessEnded(e *AuditEntry) []EndedAddressAccess {
	if e == nil {
		return nil
	}
	ended, _ := e.Details[DetailAddressAccessEnded].([]EndedAddressAccess)
	return ended
}
