package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// The audit log records who searched, read, exported and changed what.
// Reads, searches and manual syncs are written before any data is sent or
// work is queued, and refused with 503 if the entry cannot be written (fail
// closed). Changes and logins write their entry in the same transaction
// (store.WithAudit). Failed logins and logouts are written on a best-effort
// basis: they are refused or done anyway.

const errAuditUnavailable = "the audit log cannot be written; nothing was done"

// targetedEntry starts an entry for r about a user, an account or a group:
// it is recorded under that one's customer group (#470).
func (s *Server) targetedEntry(r *http.Request, action string) *store.AuditEntry {
	return s.requestEntry(r, store.TargetedEntry(store.ActorSession, action))
}

// selfEntry starts an entry for r of the user acting as themself (login,
// own profile, own reads): it is recorded under their group.
func (s *Server) selfEntry(r *http.Request, action string) *store.AuditEntry {
	return s.requestEntry(r, store.SelfEntry(store.ActorSession, action))
}

// instanceEntry starts an entry for r of instance-level work: it has no
// group, even when the admin who does it belongs to one.
func (s *Server) instanceEntry(r *http.Request, action string) *store.AuditEntry {
	return s.requestEntry(r, store.InstanceEntry(store.ActorSession, action))
}

// requestEntry fills e from r: the logged-in user, the API key or the
// device if the request used one, and the client. Every entry of an auditor's session
// also gets the grant and its owner (tagAuditor, #393).
func (s *Server) requestEntry(r *http.Request, e *store.AuditEntry) *store.AuditEntry {
	e.ClientIP, e.UserAgent = s.clientIP(r), r.UserAgent()
	if sess := currentSession(r); sess != nil {
		e.SetUser(sess.UserID, sess.UserName)
		s.tagAuditor(r.Context(), e, sess)
	}
	if k := currentAPIKey(r); k != nil {
		e.Actor, e.APIKeyID, e.APIKeyName = store.ActorAPIKey, &k.ID, k.Name
	}
	if d := currentDevice(r); d != nil {
		e.Actor, e.DeviceID, e.DeviceName = store.ActorDevice, &d.ID, d.Name
	}
	return e
}

// withAudit returns r's context with e to be written by the next store
// transaction.
func withAudit(r *http.Request, e *store.AuditEntry) context.Context {
	return store.WithAudit(r.Context(), e)
}

// audit writes e on its own. If it cannot, it answers 503 and returns false:
// the caller must then do nothing.
func (s *Server) audit(w http.ResponseWriter, r *http.Request, e *store.AuditEntry) bool {
	if err := s.store.Audit(r.Context(), *e); err != nil {
		s.failAudit(w, r, err)
		return false
	}
	return true
}

func (s *Server) failAudit(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("audit log not written; request refused", "method", r.Method, "path", r.URL.Path, "err", err)
	s.writeJSON(w, http.StatusServiceUnavailable, apiError{Error: errAuditUnavailable})
}

// auditBestEffort writes e and only logs a failure.
func (s *Server) auditBestEffort(r *http.Request, e *store.AuditEntry) {
	if err := s.store.Audit(r.Context(), *e); err != nil {
		s.log.Error("audit log entry lost", "action", e.Action, "err", err)
	}
}

// Reasons of a failed login.
const (
	reasonWrongPassword  = "wrong_password"
	reasonUnknownUser    = "unknown_user"
	reasonLocked         = "locked"
	reasonSecondFactor   = "second_factor"
	reasonUnknownPasskey = "unknown_passkey"
	reasonPasskeyInvalid = "passkey_invalid"
)

// auditLoginFailed records a refused login. u is nil when the user is not
// known.
func (s *Server) auditLoginFailed(r *http.Request, method, reason string, u *store.User) {
	var e *store.AuditEntry
	if u != nil {
		e = s.selfEntry(r, "auth.login_failed")
		e.SetUser(u.ID, u.Name)
	} else {
		e = s.instanceEntry(r, "auth.login_failed")
	}
	e.Detail("method", method)
	e.Detail("reason", reason)
	s.auditBestEffort(r, e)
}

func auditUser(e *store.AuditEntry, u *store.User) {
	e.SetTarget(store.TargetUser, strconv.FormatInt(u.ID, 10), u.Name)
}

func auditAccount(e *store.AuditEntry, a *store.Account) {
	e.SetTarget(store.TargetAccount, strconv.FormatInt(a.ID, 10), a.Name)
}

// searchFields are the list parameters recorded with a search.
var searchFields = []string{"q", "account", "folder", "from", "to", "attachment", "after", "before", "has", "gone", "group"}

// searchEntry returns the entry of a message list over the viewer's own
// accounts, or nil for a list that is a page view: plain folder lists,
// further pages (the first was logged) and expanded conversations (the
// search was logged). Lists that reach shared accounts: listEntry.
func (s *Server) searchEntry(r *http.Request) *store.AuditEntry {
	q := r.URL.Query()
	if q.Get("cursor") != "" || q.Get("thread") != "" {
		return nil
	}
	if !isSearch(q.Get) {
		return nil
	}
	e := s.selfEntry(r, "message.search")
	for _, k := range searchFields {
		if v := q.Get(k); v != "" {
			e.Detail(k, v)
		}
	}
	return e
}

// isSearch reports whether a list request sets a search parameter.
func isSearch(get func(string) string) bool {
	return slices.ContainsFunc(store.ShareSearchFields, func(k string) bool { return get(k) != "" })
}

// clientIP is the client's address: the peer, or behind a trusted proxy
// the last address in X-Forwarded-For that is not a trusted proxy. A
// missing or malformed header means the peer.
func (s *Server) clientIP(r *http.Request) netip.Addr {
	peer := peerAddr(r)
	if !s.trustedProxy(peer) {
		return peer
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return peer
		}
		if a = a.Unmap().WithZone(""); !s.trustedProxy(a) {
			return a
		}
	}
	return peer
}

func peerAddr(r *http.Request) netip.Addr {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().Unmap().WithZone("")
	}
	if a, err := netip.ParseAddr(r.RemoteAddr); err == nil {
		return a.Unmap().WithZone("")
	}
	return netip.Addr{}
}

func (s *Server) trustedProxy(a netip.Addr) bool {
	return a.IsValid() && slices.ContainsFunc(s.trustedProxies, func(p netip.Prefix) bool { return p.Contains(a) })
}

// clientAddr is the key the login limits, the invalid-key limit and the
// passkey-begin limits count per client: clientIP, behind a trusted proxy per
// client again. An IPv6 address counts per /64 (auth.LimitKey). Logs and the
// audit log keep the full address (clientIP).
func (s *Server) clientAddr(r *http.Request) string {
	if a := s.clientIP(r); a.IsValid() {
		return auth.LimitKey(a)
	}
	return r.RemoteAddr
}

// limitKeys are the keys of a for limits that also cap a whole network:
// auth.LimitKey(a) and, for IPv6, the /48 that a site usually gets.
func limitKeys(a netip.Addr) []string {
	a = a.Unmap().WithZone("")
	if a.Is6() {
		return []string{auth.LimitKey(a), netip.PrefixFrom(a, 48).Masked().String()}
	}
	return []string{auth.LimitKey(a)}
}

// Paging of GET /api/audit.
const (
	auditPageDefault = 100
	auditPageMax     = 500
	auditDefaultDays = 30
	auditUsersMax    = 100 // distinct user values in one request
	auditActionsMax  = 100 // distinct action values in one request
)

type auditTargetJSON struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// Subject of a message, only if the viewer has it too.
	Subject string `json:"subject,omitempty"`
}

type auditEntryJSON struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	User   string    `json:"user,omitempty"`
	APIKey string    `json:"apiKey,omitempty"` // the name of the API key
	// Device: the name of the device, on an entry with actor device; never
	// on a viaShare entry.
	Device    string           `json:"device,omitempty"`
	Action    string           `json:"action"`
	Target    *auditTargetJSON `json:"target"`
	ClientIP  string           `json:"clientIp,omitempty"`
	UserAgent string           `json:"userAgent,omitempty"`
	Details   json.RawMessage  `json:"details"`
	// ViaShare: another user's read of the viewer's shared account, in a
	// non-admin's page; its details are cut down to what the owner may see.
	ViaShare bool `json:"viaShare,omitempty"`
	// ViaAuditor (with viaShare): an entry of the viewer's auditor grants
	// (#393) by the auditor or by someone else, whose name is then
	// "operator".
	ViaAuditor bool `json:"viaAuditor,omitempty"`
	// Group: the customer group the entry is recorded under (#470), in an
	// admin's page only; none for entries from before 1.4.0 and
	// instance-level ones. A removed group has no name and removed: true.
	Group *auditGroupJSON `json:"group,omitempty"`
}

type auditGroupJSON struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
	// Removed: the group no longer exists; it has no name then.
	Removed bool `json:"removed,omitempty"`
}

// auditGroupNone is the group= value of the entries without a group.
const auditGroupNone = "none"

type auditPageJSON struct {
	Entries    []auditEntryJSON `json:"entries"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

// handleAudit lists audit entries, newest first: a user's own and other
// users' reads of their shared accounts, or for admins everyone's. Reading
// the log writes no entry.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sess := currentSession(r)
	now := s.currentTime()
	p := store.AuditPage{Viewer: sess.UserID, All: sess.IsAdmin, Actions: auditValues(q["action"], nil), Since: now.AddDate(0, 0, -auditDefaultDays), Until: now.Add(time.Minute)}
	var err error
	if v := q.Get("since"); v != "" {
		if p.Since, err = parseAuditBound(v, false); err != nil {
			s.fail(w, r, http.StatusBadRequest, "since: "+err.Error(), nil)
			return
		}
	}
	untilGiven := q.Get("until") != ""
	if untilGiven {
		if p.Until, err = parseAuditBound(q.Get("until"), true); err != nil {
			s.fail(w, r, http.StatusBadRequest, "until: "+err.Error(), nil)
			return
		}
	}
	// A since at or after the default until asks for a period with no
	// entries yet: an empty page, as in the search (#468). Only a range
	// given in full that contradicts itself is an error. The empty page
	// comes after every other check, so a future since skips none of them.
	empty := false
	if !p.Since.Before(p.Until) {
		if untilGiven {
			s.fail(w, r, http.StatusBadRequest, "since must be before until", nil)
			return
		}
		empty = true
	}
	if len(p.Actions) > auditActionsMax {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("at most %d action values", auditActionsMax), nil)
		return
	}
	if _, err := store.AuditActionPatterns(p.Actions); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	// Each user and actor may repeat; an entry matches if its user is one
	// of them or its actor is (a union). group (#470) is one group's id or
	// none, and intersects with them. The checks run in a fixed order (403,
	// cap, formats, lookups) so that a non-admin cannot tell existing names
	// or groups from unknown ones.
	userNames, actors := auditValues(q["user"], auth.NormalizeUserName), auditValues(q["actor"], nil)
	group := q.Get("group")
	grantText := q.Get("grant")
	if !sess.IsAdmin && (len(userNames) > 0 || len(actors) > 0 || group != "") {
		s.auditorDeniedEntry(r, sess, "GET /api/audit", reasonAdminOnly)
		s.fail(w, r, http.StatusForbidden, "only admins can see other users' entries", nil)
		return
	}
	if len(userNames) > auditUsersMax {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("at most %d user values", auditUsersMax), nil)
		return
	}
	for _, actor := range actors {
		switch actor {
		case store.ActorSession, store.ActorAPIKey, store.ActorDevice, store.ActorCLI:
		default:
			s.fail(w, r, http.StatusBadRequest, "actor must be session, api_key, device or cli", nil)
			return
		}
	}
	p.Actors = actors
	var groupID int64
	if group == auditGroupNone {
		p.NoGroup = true
	} else if group != "" {
		if groupID, err = strconv.ParseInt(group, 10, 64); err != nil || groupID <= 0 {
			s.fail(w, r, http.StatusBadRequest, "group must be a group id or none", nil)
			return
		}
	}
	// grant (#393) keeps one auditor grant's entries. A non-admin may name
	// only an own grant: an unknown and a foreign ID get the same 404 from
	// one query, before any page is read. An admin's unknown ID is a 400,
	// as for group.
	if grantText != "" {
		id, err := strconv.ParseInt(grantText, 10, 64)
		switch {
		case (err != nil || id <= 0) && sess.IsAdmin:
			s.fail(w, r, http.StatusBadRequest, "grant must be a grant id", nil)
			return
		case err != nil || id <= 0:
			s.fail(w, r, http.StatusNotFound, errNoSuchGrant, nil)
			return
		}
		if sess.IsAdmin {
			owner, err := s.store.GrantOwner(r.Context(), id)
			if errors.Is(err, store.ErrNotFound) {
				s.fail(w, r, http.StatusBadRequest, "unknown grant", nil)
				return
			}
			if err != nil {
				s.failStore(w, r, err)
				return
			}
			p.GrantOwner = owner
		} else if _, err := s.store.OwnerGrant(r.Context(), id, sess.UserID); errors.Is(err, store.ErrNotFound) {
			s.fail(w, r, http.StatusNotFound, errNoSuchGrant, nil)
			return
		} else if err != nil {
			s.failStore(w, r, err)
			return
		}
		p.GrantID = &id
	}
	if sess.IsAuditor {
		// Subjects of what the auditor reads now: the grant's scope.
		sc, ok := s.requestScope(w, r)
		if !ok {
			return
		}
		p.Scope = &sc
	}
	for _, name := range userNames {
		u, err := s.store.GetUserByName(r.Context(), name)
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		p.UserIDs = append(p.UserIDs, u.ID)
	}
	if groupID != 0 {
		// A removed group's id still selects its entries; an id no group
		// and no entry has is unknown.
		known, err := s.store.AuditGroupKnown(r.Context(), groupID)
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		if !known {
			s.fail(w, r, http.StatusBadRequest, "unknown group", nil)
			return
		}
		p.GroupID = &groupID
	}
	if c := q.Get("cursor"); c != "" {
		at, id, err := decodeAuditCursor(c)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "invalid cursor", nil)
			return
		}
		p.CursorAt, p.CursorID = &at, id
	}
	limit, err := parseLimit(q.Get("limit"), auditPageDefault, auditPageMax)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if empty {
		s.writeJSON(w, http.StatusOK, auditPageJSON{Entries: []auditEntryJSON{}})
		return
	}
	p.Limit = limit + 1 // one more tells whether there is a next page
	recs, err := s.store.ListAudit(r.Context(), p)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := auditPageJSON{Entries: make([]auditEntryJSON, 0, len(recs))}
	if len(recs) > limit {
		last := recs[limit-1]
		out.NextCursor = encodeAuditCursor(last.At, last.ID)
		recs = recs[:limit]
	}
	groups, err := s.auditGroupNames(r.Context(), sess, recs)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	for _, rec := range recs {
		if rec.Details, err = withoutHashes(rec.Action, rec.Details); err != nil {
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
		e := auditEntryJSON{
			ID: rec.ID, At: rec.At.UTC(), Actor: rec.Actor, User: rec.UserName, APIKey: rec.APIKeyName, Device: rec.DeviceName, Action: rec.Action,
			ClientIP: rec.ClientIP, UserAgent: rec.UserAgent, Details: rec.Details, ViaShare: rec.ViaShare, ViaAuditor: rec.ViaAuditor,
		}
		if rec.TargetType != "" {
			e.Target = &auditTargetJSON{Type: rec.TargetType, ID: rec.TargetID, Name: rec.TargetName, Subject: rec.Subject}
		}
		if sess.IsAdmin && rec.GroupID != nil {
			name, ok := groups[*rec.GroupID]
			e.Group = &auditGroupJSON{ID: *rec.GroupID, Name: name, Removed: !ok}
		}
		out.Entries = append(out.Entries, e)
	}
	s.writeJSON(w, http.StatusOK, out)
}

// withoutHashes leaves the list of messages out of the details of a bulk
// fetch and of a change of tags and notes: up to 200 hashes would make a
// page of the Log large. The number of messages stays, and ./archivum audit writes the list.
func withoutHashes(action string, details json.RawMessage) (json.RawMessage, error) {
	list := map[string]string{actionSyncBatch: detailHashes, actionAnnotationChange: store.DetailAnnotationChanges}[action]
	if list == "" {
		return details, nil
	}
	var d map[string]json.RawMessage
	if err := json.Unmarshal(details, &d); err != nil {
		return nil, err
	}
	delete(d, list)
	return json.Marshal(d)
}

// auditGroupNames returns the names of the customer groups, by id, for an
// admin's page that has entries with a group: one lookup per page. Others
// get none, as they never see a group.
func (s *Server) auditGroupNames(ctx context.Context, sess *store.Session, recs []store.AuditRecord) (map[int64]string, error) {
	if !sess.IsAdmin || !slices.ContainsFunc(recs, func(r store.AuditRecord) bool { return r.GroupID != nil }) {
		return nil, nil
	}
	list, err := s.store.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(list))
	for _, g := range list {
		out[g.ID] = g.Name
	}
	return out, nil
}

// auditValues returns the non-empty values of a repeatable parameter in
// order, each once, after norm if given.
func auditValues(vs []string, norm func(string) string) []string {
	var out []string
	seen := make(map[string]bool, len(vs))
	for _, v := range vs {
		if v == "" {
			continue
		}
		if norm != nil {
			v = norm(v)
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// parseAuditBound reads YYYY-MM-DD (midnight UTC) or RFC 3339. A plain date
// as the end includes that day.
func parseAuditBound(v string, end bool) (time.Time, error) {
	if t, err := time.Parse(time.DateOnly, v); err == nil {
		if end {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("want YYYY-MM-DD or RFC 3339, got %q", v)
	}
	return t, nil
}

func encodeAuditCursor(at time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)))
}

func decodeAuditCursor(c string) (time.Time, int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, 0, err
	}
	ts, idText, ok := strings.Cut(string(b), "|")
	if !ok {
		return time.Time{}, 0, errors.New("malformed cursor")
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, 0, err
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	return at, id, err
}
