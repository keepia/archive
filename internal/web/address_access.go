package web

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// Access by address (pklnx/archivum#128). The owner of an smtp (journal)
// account lets users of their customer group read the journal mail of
// given addresses within periods of whole days in UTC. Only the owner
// gives and changes it, with a session; the owner or an admin removes it;
// an admin sees a user's entries. A reader reads through the same routes
// as their own mail: the store's scope decides (store.ViewerScope), and
// every read is audited like a read of a shared account.

// The codes of a refused entry (409).
const (
	errAccessNotSMTP   = "not_smtp"
	errAccessRemoved   = "removed"
	errAccessOwner     = "owner"
	errAccessAuditor   = "auditor"
	errAccessReceiving = "receiving"
	errAccessOverlap   = "overlap"
	errAccessLimit     = "limit"
	errAccessChanged   = "changed"
	errAccessWiden     = "widen"
)

// addressAccessJSON is one entry as the owner sees it on their account.
type addressAccessJSON struct {
	ID      int64  `json:"id"`
	User    string `json:"user"`
	Address string `json:"address"`
	// From is the first day, Until the last day (included) or null for an
	// open end: YYYY-MM-DD, days in UTC.
	From   string  `json:"from"`
	Until  *string `json:"until"`
	Shared bool    `json:"shared"`
	Source string  `json:"source"`
}

// readerAddressJSON is one of the reader's own entries, on an account in
// shared with byAddress.
type readerAddressJSON struct {
	Address string  `json:"address"`
	From    string  `json:"from"`
	Until   *string `json:"until"`
	Shared  bool    `json:"shared"`
}

// userAddressAccessJSON is an entry a user holds as reader, for an admin.
type userAddressAccessJSON struct {
	ID int64 `json:"id"`
	// Account names the journal account: owner/name.
	Account string  `json:"account"`
	Address string  `json:"address"`
	From    string  `json:"from"`
	Until   *string `json:"until"`
	Source  string  `json:"source"`
}

func untilJSON(day string) *string {
	if day == "" {
		return nil
	}
	return &day
}

func entryJSON(a store.AddressAccess) addressAccessJSON {
	return addressAccessJSON{ID: a.ID, User: a.User, Address: a.Address, From: a.From, Until: untilJSON(a.Until), Shared: a.Shared, Source: a.Source}
}

// addressAccessIn is the body of POST and PATCH; PATCH takes only the
// period.
type addressAccessIn struct {
	User    string  `json:"user"`
	Address string  `json:"address"`
	From    string  `json:"from"`
	Until   *string `json:"until"`
}

type addressPeriodIn struct {
	From  string  `json:"from"`
	Until *string `json:"until"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// failAccess answers a refused entry: invalid input 400, a refusal 409
// with its code, everything else as failStore.
func (s *Server) failAccess(w http.ResponseWriter, r *http.Request, err error) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{store.ErrAccessNotSMTP, errAccessNotSMTP}, {store.ErrAccessRemoved, errAccessRemoved},
		{store.ErrAccessOwner, errAccessOwner}, {store.ErrAccessAuditor, errAccessAuditor},
		{store.ErrAccessReceiving, errAccessReceiving}, {store.ErrAccessOverlap, errAccessOverlap},
		{store.ErrAccessLimit, errAccessLimit}, {store.ErrAccessWiden, errAccessWiden},
		{store.ErrStale, errAccessChanged},
	} {
		if errors.Is(err, c.err) {
			msg := c.err.Error()
			if errors.Is(c.err, store.ErrStale) {
				msg = "the account changed in the meantime"
			}
			s.writeJSON(w, http.StatusConflict, apiError{Error: msg, Code: c.code})
			return
		}
	}
	for _, bad := range []error{store.ErrAccessAddress, store.ErrAccessDay, store.ErrAccessPeriod} {
		if errors.Is(err, bad) {
			s.fail(w, r, http.StatusBadRequest, bad.Error(), nil)
			return
		}
	}
	if errors.Is(err, store.ErrShareOtherGroup) {
		// The user moved to another group since the lookup.
		s.fail(w, r, http.StatusNotFound, errNoUserInGroup, nil)
		return
	}
	s.failStore(w, r, err)
}

// handleAddAddressAccess lets a user of the owner's group read the journal
// mail of an address: only the account's owner, on their own smtp account.
// An unknown name and a user of another group get the same 404.
func (s *Server) handleAddAddressAccess(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.GetOwnedAccount(r.Context(), userID(r), r.PathValue("name"))
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	var in addressAccessIn
	if !s.decode(w, r, &in) {
		return
	}
	// The input first: a 400 tells nothing about the user.
	address, err := store.ValidateAccessAddress(in.Address)
	if err != nil {
		s.failAccess(w, r, err)
		return
	}
	from, until, err := store.ParseAccessPeriod(in.From, deref(in.Until))
	if err != nil {
		s.failAccess(w, r, err)
		return
	}
	u, err := s.store.GetUserByNameInGroup(r.Context(), auth.NormalizeUserName(in.User), currentSession(r).GroupID)
	if errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, errNoUserInGroup, nil)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	e := s.targetedEntry(r, "account.access_add")
	auditAccount(e, a)
	entry, err := s.store.AddAddressAccess(withAudit(r, e), a.Ref(), u.ID, address, from, until)
	if err != nil {
		s.failAccess(w, r, err)
		return
	}
	s.log.Info("access by address added", "account", a.Name, "user", u.Name, "entry", entry.ID)
	entries, err := s.store.AccountAddressAccess(r.Context(), []int64{a.ID})
	if err == nil {
		for _, x := range entries[a.ID] {
			if x.ID == entry.ID {
				entry.Shared = x.Shared
			}
		}
	}
	s.writeJSON(w, http.StatusCreated, entryJSON(entry))
}

// accessEntryTarget reads an entry's account for the audit entry's target:
// ErrNotFound if the entry is gone. The store checks the owner again
// under its locks.
func (s *Server) accessEntryTarget(r *http.Request) (int64, *store.Account, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, nil, store.ErrNotFound
	}
	entry, err := s.store.GetAddressAccessEntry(r.Context(), id)
	if err != nil {
		return 0, nil, err
	}
	a, err := s.store.GetAccount(r.Context(), entry.AccountID)
	if err != nil {
		return 0, nil, err
	}
	return id, a, nil
}

// handleChangeAddressAccess sets an entry's period: only the account's
// owner. On a removed account the period may only be narrowed.
func (s *Server) handleChangeAddressAccess(w http.ResponseWriter, r *http.Request) {
	var in addressPeriodIn
	if !s.decode(w, r, &in) {
		return
	}
	from, until, err := store.ParseAccessPeriod(in.From, deref(in.Until))
	if err != nil {
		s.failAccess(w, r, err)
		return
	}
	me := userID(r)
	id, a, err := s.accessEntryTarget(r)
	if err == nil && (a.OwnerID == nil || *a.OwnerID != me) {
		err = store.ErrNotFound // another owner's entry: as if there were none
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	e := s.targetedEntry(r, "account.access_change")
	auditAccount(e, a)
	entry, err := s.store.ChangeAddressAccess(withAudit(r, e), id, &me, from, until)
	if err != nil {
		s.failAccess(w, r, err)
		return
	}
	entries, err := s.store.AccountAddressAccess(r.Context(), []int64{a.ID})
	if err == nil {
		for _, x := range entries[a.ID] {
			if x.ID == entry.ID {
				entry.Shared = x.Shared
			}
		}
	}
	s.writeJSON(w, http.StatusOK, entryJSON(entry))
}

// handleRemoveAddressAccess ends an entry at once: the account's owner, or
// any admin. Removed accounts allow it too.
func (s *Server) handleRemoveAddressAccess(w http.ResponseWriter, r *http.Request) {
	me := userID(r)
	admin := currentSession(r).IsAdmin
	id, a, err := s.accessEntryTarget(r)
	if err == nil && !admin && (a.OwnerID == nil || *a.OwnerID != me) {
		err = store.ErrNotFound
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	owner, reason := &me, "owner"
	if a.OwnerID == nil || *a.OwnerID != me {
		owner, reason = nil, "admin"
	}
	e := s.targetedEntry(r, "account.access_remove")
	auditAccount(e, a)
	if _, err := s.store.RemoveAddressAccess(withAudit(r, e), id, owner, reason); err != nil {
		s.failAccess(w, r, err)
		return
	}
	s.log.Info("access by address removed", "account", a.Name, "entry", id, "by", reason)
	w.WriteHeader(http.StatusNoContent)
}

// handleListUserAddressAccess lists the entries a user holds as reader:
// admins only.
func (s *Server) handleListUserAddressAccess(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminFor(w, r, "only admins can list a user's access by address") {
		return
	}
	u, err := s.store.GetUserByName(r.Context(), auth.NormalizeUserName(r.PathValue("name")))
	if errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, "user not found", nil)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	rows, err := s.store.ReaderAddressAccess(r.Context(), u.ID)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := make([]userAddressAccessJSON, 0, len(rows))
	for _, x := range rows {
		out = append(out, userAddressAccessJSON{ID: x.ID, Account: x.Owner + "/" + x.Account, Address: x.Address, From: x.From, Until: untilJSON(x.Until), Source: x.Source})
	}
	s.writeJSON(w, http.StatusOK, out)
}
