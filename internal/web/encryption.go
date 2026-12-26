package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// Content encryption of an account (#22, part 3b; pklnx/archivum#110):
// PUT /api/accounts/{name}/encryption switches it, GET /api/accounts shows
// its state, progress and lock.
//
// Who may switch (maintainer decision 2 on #22):
//   - On: the owner of an account on its own store, an admin; an account
//     on its group's store only an admin, since switching on runs a
//     separation (403 encryption_needs_admin for an owner who is not one).
//   - Off: only the account's owner (403 encryption_owner_only for anyone
//     else: admins, users it is shared with), and never while the owner's
//     group locks it (409 encryption_locked), then with the step-up of
//     auditor grants: the password and, with 2FA, a code (401). The
//     checks run in this order, so a refused caller spends no login
//     attempt. The typed confirmation is the web UI's.
//
// Auditors never reach the route (it is not on their allowlist): their
// request answers 403 and writes auditor.denied. The operator switches
// with ./archivum account encrypt.

// Codes of the switch's refusals.
const (
	errEncryptionOwnerOnly  = "encryption_owner_only"
	errEncryptionNeedsAdmin = "encryption_needs_admin"
	errEncryptionLocked     = "encryption_locked"
	errEncryptionAtRestOff  = "encryption_at_rest_off"
)

// encryptionInput is the body of PUT /api/accounts/{name}/encryption.
type encryptionInput struct {
	On *bool `json:"on"`
	// CurrentPassword and Code (TOTP or recovery code, with 2FA on) are
	// the step-up of switching off.
	CurrentPassword string `json:"currentPassword"`
	Code            string `json:"code"`
}

// encryptionProgressJSON is the open run of an account's content
// encryption in GET /api/accounts: its direction ("on", "off", or
// "reseal" after a rekey), the rows to convert and converted, and while it
// waits, why ("separation", "split", "file", "deferred") and for how many
// rows.
type encryptionProgressJSON struct {
	Direction   string  `json:"direction"`
	RowsTotal   int64   `json:"rowsTotal"`
	RowsDone    int64   `json:"rowsDone"`
	Waiting     *string `json:"waiting"`
	WaitingRows int64   `json:"waitingRows"`
}

// encryptionFields fills the content encryption fields of an account.
func encryptionFields(j *accountJSON, e store.AccountEncryption) {
	j.Encryption, j.EncryptionLocked, j.OwnStore = e.State, e.Locked, e.OwnStore
	if e.State == "" {
		j.Encryption = store.ContentOff
	}
	if e.Run != nil {
		p := &encryptionProgressJSON{Direction: e.Run.Direction, RowsTotal: e.Run.Total, RowsDone: e.Run.Done, WaitingRows: e.Run.WaitingRows}
		if e.Run.Waiting != "" {
			w := e.Run.Waiting
			p.Waiting = &w
		}
		j.EncryptionProgress = p
	}
}

// encryptionAccount finds the account of the switch: the caller's own
// account named in the path, or with ?owner=USER another user's. An admin
// finds every user's accounts; anyone else only those shared with them
// (and is then refused); other names are not found, like names that do
// not exist. own tells that the caller owns it.
func (s *Server) encryptionAccount(w http.ResponseWriter, r *http.Request) (a *store.Account, own, ok bool) {
	sess := currentSession(r)
	name := r.PathValue("name")
	ownerName := r.URL.Query().Get("owner")
	if ownerName == "" || auth.NormalizeUserName(ownerName) == sess.UserName {
		a, err := s.store.GetOwnedAccount(r.Context(), sess.UserID, name)
		if err != nil {
			s.failStore(w, r, err)
			return nil, false, false
		}
		return a, true, true
	}
	notFound := func() {
		s.fail(w, r, http.StatusNotFound, "account not found", nil)
	}
	u, err := s.store.GetUserByName(r.Context(), auth.NormalizeUserName(ownerName))
	if errors.Is(err, store.ErrNotFound) {
		notFound()
		return nil, false, false
	}
	if err != nil {
		s.failStore(w, r, err)
		return nil, false, false
	}
	a, err = s.store.GetOwnedAccount(r.Context(), u.ID, name)
	if errors.Is(err, store.ErrNotFound) {
		notFound()
		return nil, false, false
	}
	if err != nil {
		s.failStore(w, r, err)
		return nil, false, false
	}
	if !sess.IsAdmin {
		sc, err := s.store.ViewerScope(r.Context(), sess.UserID)
		if err != nil {
			s.failStore(w, r, err)
			return nil, false, false
		}
		shared := false
		for _, x := range sc.Accounts {
			if x.ID == a.ID {
				shared = true
			}
		}
		if !shared {
			notFound()
			return nil, false, false
		}
	}
	return a, false, true
}

// handleSetAccountEncryption is PUT /api/accounts/{name}/encryption with
// {"on": true|false}; switching off also takes "currentPassword" and
// "code". It answers the new state; an account already switched that way
// answers its state with "changed": false.
func (s *Server) handleSetAccountEncryption(w http.ResponseWriter, r *http.Request) {
	var in encryptionInput
	if !s.decode(w, r, &in) {
		return
	}
	// The account first: a name the caller may not see answers 404
	// whatever the body, like every route under /api/accounts/{name}.
	a, own, ok := s.encryptionAccount(w, r)
	if !ok {
		return
	}
	if in.On == nil {
		s.fail(w, r, http.StatusBadRequest, `invalid request body: "on" is true or false`, nil)
		return
	}
	if a.RemovedAt != nil {
		s.fail(w, r, http.StatusConflict, "account was removed; its archived mail is kept, but it cannot be changed", nil)
		return
	}
	sess := currentSession(r)
	unchanged := func(state string) {
		s.writeJSON(w, http.StatusOK, map[string]any{"encryption": state, "changed": false})
	}
	var opts store.ContentSwitchOptions
	if *in.On {
		if !own && !sess.IsAdmin {
			s.writeJSON(w, http.StatusForbidden, apiError{Error: "only the account's owner or an admin can switch its content encryption on",
				Code: errEncryptionOwnerOnly})
			return
		}
		if !sess.IsAdmin {
			// An owner: the store refuses, under the account's lock, an
			// account that is not theirs any more or uses its group's store.
			opts = store.ContentSwitchOptions{Owner: sess.UserID, NoSeparation: true}
		}
	} else {
		// Owner, lock, step-up, in this order.
		if !own {
			s.writeJSON(w, http.StatusForbidden, apiError{Error: store.ErrContentOwnerOnly.Error(), Code: errEncryptionOwnerOnly})
			return
		}
		if a.ContentEncryption == store.ContentOff || a.ContentEncryption == store.ContentDisabling {
			unchanged(a.ContentEncryption)
			return
		}
		if err := s.store.ContentSwitchLock(r.Context(), a.ID); err != nil {
			s.failEncryption(w, r, err)
			return
		}
		if _, ok := s.checkOwnLogin(w, r, in.CurrentPassword, in.Code); !ok {
			return
		}
		opts = store.ContentSwitchOptions{Owner: sess.UserID}
	}
	e := s.targetedEntry(r, "account.encryption")
	auditAccount(e, a)
	var sw store.ContentSwitch
	var err error
	if *in.On {
		// What is refused, or on already, takes no lock and no place.
		if err = s.store.ContentSwitchAllowed(r.Context(), a.ID, opts); err == nil {
			ran := s.inKeyPlace(withAudit(r, e), func(ctx context.Context) {
				sw, err = s.store.SwitchContentEncryptionAs(ctx, a.ID, true, s.contentKeyWrap, opts)
			})
			if !ran {
				return
			}
		}
	} else {
		sw, err = s.store.SwitchContentEncryptionAs(withAudit(r, e), a.ID, false, nil, opts)
	}
	if errors.Is(err, store.ErrContentUnchanged) {
		st, serr := s.store.AccountContentState(r.Context(), a.ID)
		if serr != nil {
			s.failStore(w, r, serr)
			return
		}
		unchanged(st.State)
		return
	}
	if err != nil {
		s.failEncryption(w, r, err)
		return
	}
	s.log.Info("account content encryption switched", "account", a.Name, "from", sw.From, "to", sw.To, "by", sess.UserName)
	s.writeJSON(w, http.StatusOK, map[string]any{"encryption": sw.To, "changed": true, "separation": sw.Separation != nil})
}

// inKeyPlace runs a switch on or a group default on, which may create the
// first content key and then seals all users' own tags and notes. One runs
// at a time (store.ContentKeyPlace), and once begun it goes on to its end,
// also when the caller has gone: otherwise requests that are dropped and
// repeated would each cost those minutes, and many at once would hold the
// database's connections. ctx is the request's; run's has its values and
// ends only with the server. It returns false, without running run, when
// the request ended while it waited: nobody reads an answer then.
func (s *Server) inKeyPlace(ctx context.Context, run func(ctx context.Context)) bool {
	release, err := s.store.ContentKeyPlace(ctx)
	if err != nil {
		return false
	}
	defer release()
	if ctx.Err() != nil { // the place came free as the request ended
		return false
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(s.running, cancel)()
	run(ctx)
	return true
}

// failEncryption answers a refused switch or group default.
func (s *Server) failEncryption(w http.ResponseWriter, r *http.Request, err error) {
	var locked *store.ContentLockedError
	var atRest *store.AtRestNotOnError
	switch {
	case errors.Is(err, store.ErrContentOwnerOnly):
		s.writeJSON(w, http.StatusForbidden, apiError{Error: err.Error(), Code: errEncryptionOwnerOnly})
	case errors.Is(err, store.ErrContentNeedsAdmin):
		s.writeJSON(w, http.StatusForbidden, apiError{Error: err.Error(), Code: errEncryptionNeedsAdmin})
	case errors.As(err, &locked):
		s.writeJSON(w, http.StatusConflict, apiError{Error: err.Error(), Code: errEncryptionLocked})
	case errors.As(err, &atRest):
		s.writeJSON(w, http.StatusConflict, apiError{Error: err.Error(), Code: errEncryptionAtRestOff})
	case errors.Is(err, store.ErrNoContentKey):
		// Encryption at rest is on, but this server opened no keyring.
		s.writeJSON(w, http.StatusConflict, apiError{Error: err.Error(), Code: errEncryptionAtRestOff})
	default:
		s.failStore(w, r, err)
	}
}

// userAccountJSON is one account in GET /api/users/{name}/accounts: only
// what the user's page on the Users page needs (pklnx/archivum#118). The
// fields are an allowlist, pinned by TestUserAccountsFields and the
// UserAccount schema.
type userAccountJSON struct {
	Name       string `json:"name"`
	Removed    bool   `json:"removed"`
	Encryption string `json:"encryption"`
	OwnStore   bool   `json:"ownStore"`
}

// handleListUserAccounts is GET /api/users/{name}/accounts: the accounts
// the named user owns, by name, removed ones too, with their content
// encryption state and whether each has a store of its own. Admins only
// (403 before any lookup); accounts shared with the user are not listed.
// An admin switches one on with PUT /api/accounts/{name}/encryption?owner=.
func (s *Server) handleListUserAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminFor(w, r, "only admins can list a user's accounts") {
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
	accounts, err := s.store.ListOwnedAccounts(r.Context(), u.ID)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	enc, err := s.store.OwnedAccountsEncryption(r.Context(), u.ID)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := make([]userAccountJSON, 0, len(accounts))
	for _, a := range accounts {
		// An account missing from enc (created between the two reads)
		// reads as off on the group store; the switch decides anyway.
		e := enc[a.ID]
		j := userAccountJSON{Name: a.Name, Removed: a.RemovedAt != nil, Encryption: e.State, OwnStore: e.OwnStore}
		if j.Encryption == "" {
			j.Encryption = store.ContentOff
		}
		out = append(out, j)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

// setGroupEncryption is PATCH /api/groups/{id} with {"encryptionDefault":
// b}, {"encryptionLocked": b} or {"noOfflineCopies": b}. The default on needs encryption at rest
// on (409 encryption_at_rest_off) and creates the first content key.
// Audited as group.encryption with the setting and its old and new value.
func (s *Server) setGroupEncryption(w http.ResponseWriter, r *http.Request, id int64, setting string, value bool) {
	var c store.GroupEncryptionChange
	var err error
	set := func(ctx context.Context) {
		c, err = s.store.SetGroupEncryption(ctx, id, setting, value, s.contentKeyWrap)
	}
	ctx := withAudit(r, s.targetedEntry(r, "group.encryption"))
	if setting == store.GroupEncryptionDefault && value {
		if !s.inKeyPlace(ctx, set) {
			return
		}
	} else {
		set(ctx)
	}
	if errors.Is(err, store.ErrUnknownGroup) {
		s.fail(w, r, http.StatusNotFound, "no such group", nil)
		return
	}
	if err != nil {
		s.failEncryption(w, r, err)
		return
	}
	if c.Changed {
		s.log.Info("group encryption set", "group", c.Group, "setting", setting, "value", value, "by", currentSession(r).UserName)
	}
	w.WriteHeader(http.StatusNoContent)
}
