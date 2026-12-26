package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// User management for admins. Admins manage logins only: they never see
// other users' accounts or mail, just how many accounts a user has.

type adminUserJSON struct {
	Name               string `json:"name"`
	Admin              bool   `json:"admin"`
	Locked             bool   `json:"locked"`
	MustChangePassword bool   `json:"mustChangePassword"`
	TwoFactorEnabled   bool   `json:"twoFactorEnabled"`
	Passkeys           int64  `json:"passkeys"`
	// APIKeys counts the user's keys that are neither revoked nor expired.
	APIKeys  int64 `json:"apiKeys"`
	Accounts int64 `json:"accounts"`
	// FailingAccounts counts the user's accounts whose syncs keep failing.
	FailingAccounts int64      `json:"failingAccounts"`
	CreatedAt       time.Time  `json:"createdAt"`
	LastLoginAt     *time.Time `json:"lastLoginAt"`
	// Self marks the logged-in admin, whose own row cannot be changed here.
	Self bool `json:"self"`
	// Group is the user's customer group (#470).
	Group groupRefJSON `json:"group"`
	// Auditor: the user reads only through auditor grants (#393).
	Auditor bool `json:"auditor"`
}

// requireAdmin rejects requests from users who are not admins.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	return s.requireAdminFor(w, r, "only admins can manage users")
}

// requireAdminFor is requireAdmin with the reason in the 403 answer.
func (s *Server) requireAdminFor(w http.ResponseWriter, r *http.Request, msg string) bool {
	if sess := currentSession(r); sess == nil || !sess.IsAdmin {
		s.fail(w, r, http.StatusForbidden, msg, nil)
		return false
	}
	return true
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	owned, err := s.store.CountOwnedAccounts(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	passkeys, err := s.store.PasskeyCounts(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	apiKeys, err := s.store.APIKeyCounts(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	failing, err := s.store.CountFailingByOwner(r.Context(), s.alertAfter)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	groups, err := s.groupRefs(r)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := make([]adminUserJSON, 0, len(users))
	for _, u := range users {
		out = append(out, adminUserJSON{
			Name: u.Name, Admin: u.IsAdmin, Locked: u.LockedAt != nil, MustChangePassword: u.MustChangePassword, TwoFactorEnabled: u.TwoFactorEnabled,
			Passkeys: passkeys[u.ID], APIKeys: apiKeys[u.ID], Accounts: owned[u.ID], FailingAccounts: failing[u.ID], CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt, Self: u.ID == userID(r),
			Group: groups[u.GroupID], Auditor: u.IsAuditor,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

type newUserInput struct {
	Name  string `json:"name"`
	Admin bool   `json:"admin"`
	// Group is the customer group's id (#470): required while several
	// groups exist, otherwise the only one.
	Group *int64 `json:"group"`
	// Auditor creates an auditor (#393): never an admin, never the first
	// user; owners of the group then grant it access.
	Auditor bool `json:"auditor"`
}

// generatedPasswordJSON carries a generated password. It is shown to the
// admin once and never stored or logged in plain text.
type generatedPasswordJSON struct {
	Name     string `json:"name"`
	Password string `json:"password"`
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var in newUserInput
	if !s.decode(w, r, &in) {
		return
	}
	name := auth.NormalizeUserName(in.Name)
	if err := auth.ValidateUserName(name); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	pw, hash, ok := s.generatePassword(w, r)
	if !ok {
		return
	}
	e := s.targetedEntry(r, "user.add")
	e.SetTarget(store.TargetUser, "", name) // the ID is set when it exists
	if in.Admin && in.Auditor {
		s.fail(w, r, http.StatusBadRequest, store.ErrAuditorAdmin.Error(), nil)
		return
	}
	e.Detail("admin", in.Admin)
	nu := store.NewUser{Name: name, PasswordHash: hash, Admin: in.Admin, Generated: true, Auditor: in.Auditor}
	if in.Group != nil {
		if *in.Group <= 0 {
			s.fail(w, r, http.StatusBadRequest, store.ErrUnknownGroup.Error(), nil)
			return
		}
		nu.GroupID = *in.Group
	}
	if _, err := s.store.CreateUserInGroup(withAudit(r, e), nu); err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			s.fail(w, r, http.StatusConflict, fmt.Sprintf("a user named %q already exists", name), nil)
			return
		case errors.Is(err, store.ErrGroupRequired), errors.Is(err, store.ErrUnknownGroup),
			errors.Is(err, store.ErrAuditorAdmin), errors.Is(err, store.ErrFirstUserAuditor):
			s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}
		s.failStore(w, r, err)
		return
	}
	s.log.Info("user added", "user", name, "admin", in.Admin, "auditor", in.Auditor, "by", currentSession(r).UserName)
	s.writeJSON(w, http.StatusCreated, generatedPasswordJSON{Name: name, Password: pw})
}

func (s *Server) generatePassword(w http.ResponseWriter, r *http.Request) (pw, hash string, ok bool) {
	pw, err := auth.GeneratePassword()
	if err == nil {
		hash, err = s.hasher.Hash(r.Context(), pw)
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return "", "", false
	}
	return pw, hash, true
}

// pathUser loads the user named in the URL for an admin action on someone
// else: admins change their own login through the profile page.
func (s *Server) pathUser(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	if !s.requireAdmin(w, r) {
		return nil, false
	}
	u, err := s.store.GetUserByName(r.Context(), auth.NormalizeUserName(r.PathValue("name")))
	if err != nil {
		s.failStore(w, r, err)
		return nil, false
	}
	if u.ID == userID(r) {
		s.fail(w, r, http.StatusForbidden, "you cannot change your own login here; use the profile page, or ask another admin", nil)
		return nil, false
	}
	return u, true
}

// passwordResetInput is the optional body of a password reset. Passkeys
// are removed and API keys revoked unless removePasskeys or revokeApiKeys
// is false: after a compromise a new password alone would not lock the
// attacker out.
type passwordResetInput struct {
	RemovePasskeys *bool `json:"removePasskeys"`
	RevokeAPIKeys  *bool `json:"revokeApiKeys"`
}

func (s *Server) handleResetUserPassword(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	var in passwordResetInput
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		s.fail(w, r, http.StatusBadRequest, "invalid request body: "+err.Error(), nil)
		return
	}
	removePasskeys := in.RemovePasskeys == nil || *in.RemovePasskeys
	revokeKeys := in.RevokeAPIKeys == nil || *in.RevokeAPIKeys
	pw, hash, ok := s.generatePassword(w, r)
	if !ok {
		return
	}
	e := s.targetedEntry(r, "user.password_reset")
	auditUser(e, u)
	e.Detail("passkeys_removed", removePasskeys)
	by := userID(r)
	opts := store.PasswordReset{MustChange: true, DropPasskeys: removePasskeys, RevokeAPIKeys: revokeKeys, By: &by}
	if err := s.store.SetUserPassword(withAudit(r, e), u.ID, hash, opts); err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("password reset", "user", u.Name, "passkeysRemoved", removePasskeys, "apiKeysRevoked", e.Details["api_keys_revoked"],
		"by", currentSession(r).UserName)
	s.writeJSON(w, http.StatusOK, generatedPasswordJSON{Name: u.Name, Password: pw})
}

// userChange is the body of PATCH /api/users/{name}: exactly one field.
type userChange struct {
	Admin  *bool `json:"admin"`
	Locked *bool `json:"locked"`
	// Group moves the user into that customer group (#470).
	Group *int64 `json:"group"`
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	var in userChange
	if !s.decode(w, r, &in) {
		return
	}
	fields := 0
	for _, set := range []bool{in.Admin != nil, in.Locked != nil, in.Group != nil} {
		if set {
			fields++
		}
	}
	if fields != 1 {
		s.fail(w, r, http.StatusBadRequest, "send exactly one of admin, locked and group", nil)
		return
	}
	if in.Group != nil {
		s.changeUserGroup(w, r, u, *in.Group)
		return
	}
	var err error
	// A locked owner's SMTP secrets and journal addresses keep working
	// (#395 decision 9): the answer to a lock counts them, so the admin can
	// revoke them. They are counted before the lock, so a failure changes
	// nothing.
	var smtpActive, journalActive int64
	if in.Locked != nil && *in.Locked {
		if smtpActive, journalActive, err = s.smtpCredentialsActive(r, u); err != nil {
			s.failStore(w, r, err)
			return
		}
	}
	e := s.targetedEntry(r, "user.change")
	auditUser(e, u)
	switch {
	case in.Admin != nil:
		e.Detail("admin", *in.Admin)
		err = s.store.SetUserAdmin(withAudit(r, e), u.ID, *in.Admin)
	default:
		e.Detail("locked", *in.Locked)
		err = s.store.SetUserLocked(withAudit(r, e), u.ID, *in.Locked)
	}
	if errors.Is(err, store.ErrLastAdmin) {
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("%q is the last admin who can log in", u.Name), nil)
		return
	}
	if errors.Is(err, store.ErrAuditorAdmin) {
		s.fail(w, r, http.StatusConflict, err.Error(), nil)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("user changed", "user", u.Name, "by", currentSession(r).UserName)
	if in.Locked != nil {
		s.writeJSON(w, http.StatusOK, userLockJSON{SMTPCredentialsActive: smtpActive, SMTPJournalAddressesActive: journalActive})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// userLockJSON answers a lock or unlock.
type userLockJSON struct {
	// SMTPCredentialsActive counts the usable SMTP secrets and journal
	// addresses of the smtp accounts the locked user owns, which the lock
	// does not stop; 0 for an unlock.
	SMTPCredentialsActive int64 `json:"smtpCredentialsActive"`
	// SMTPJournalAddressesActive is the part of SMTPCredentialsActive that
	// are journal addresses (pklnx/archivum#21), so the web UI names
	// secrets and journal addresses apart.
	SMTPJournalAddressesActive int64 `json:"smtpJournalAddressesActive"`
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	e := s.targetedEntry(r, "user.remove")
	auditUser(e, u)
	err := s.store.DeleteUser(withAudit(r, e), u.ID)
	switch {
	case errors.Is(err, store.ErrLastAdmin):
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("%q is the last admin who can log in", u.Name), nil)
		return
	case errors.Is(err, store.ErrOwnsAccounts):
		n := int64(0)
		if owned, cerr := s.store.CountOwnedAccounts(r.Context()); cerr == nil {
			n = owned[u.ID]
		}
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("%q still owns %d account(s); move them to another user on the command line first (account move)", u.Name, n), nil)
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	s.log.Info("user removed", "user", u.Name, "by", currentSession(r).UserName)
	if u.IsAuditor {
		// The grants the removal revoked (#393, decision 27); they stay in
		// their owners' lists as history.
		revoked, _ := e.Details["grants_revoked"].([]store.RevokedGrant)
		if revoked == nil {
			revoked = []store.RevokedGrant{}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"grantsRevoked": revoked})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type passwordChangeInput struct {
	Current string `json:"current"`
	New     string `json:"new"`
}

// handleChangeOwnPassword lets every user change their password, also a
// generated one they must replace. The current password is checked with the
// same limits as a login.
func (s *Server) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request) {
	var in passwordChangeInput
	if !s.decode(w, r, &in) {
		return
	}
	sess := currentSession(r)
	a := s.beginAttempt(w, r, sess.UserName, errTooManyAttempts)
	if a == nil {
		return
	}
	defer a.Release()
	u, err := s.store.GetUserByName(r.Context(), sess.UserName)
	if err != nil {
		a.Release()
		s.failStore(w, r, err)
		return
	}
	ok := false
	if len(in.Current) <= auth.MaxPasswordLength {
		if ok, _, err = s.verifyPassword(r.Context(), u.PasswordHash, in.Current); err != nil {
			a.Release()
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
	}
	if !ok {
		a.Fail()
		s.fail(w, r, http.StatusUnauthorized, "the current password is wrong", nil)
		return
	}
	if u.TwoFactorEnabled {
		// Only half of what a login needs: the failures stay counted, or
		// whoever knows the password could guess codes without a limit.
		a.Release()
	} else {
		a.Succeed()
	}
	if err := auth.ValidatePassword(in.New); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if in.New == in.Current {
		s.fail(w, r, http.StatusBadRequest, "choose a password different from the current one", nil)
		return
	}
	hash, err := s.hasher.Hash(r.Context(), in.New)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	// The version read with the session, before the body (checkOwnLogin).
	if err := s.store.ChangeOwnPassword(withAudit(r, s.selfEntry(r, "profile.password_change")), u.ID, sess.TwoFactorVersion, hash, auth.HashSessionToken(s.sessionToken(r))); err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("password changed", "user", u.Name)
	w.WriteHeader(http.StatusNoContent)
}
