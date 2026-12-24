package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/pklnx/archivum/internal/store"
)

// The offline copy of a device (pklnx/archivum#245): the accounts it may
// copy, the feed of changes, and the walk over an account's locations.
// These hold no mail content; offline_bulk.go does. Only accessOffline opens them, and each
// answers from the user's OfflineScope: their own accounts, without those
// a customer group rules out. docs/development/architecture.md, "Offline
// copies: the change log", describes the protocol.

// offlineReasonGroup is the reason of an account without an offline copy:
// the setting of its customer group.
const offlineReasonGroup = "group_setting"

// offlineAccountJSON is an own account in GET /api/offline/accounts. Its
// tag in the feed is a hash over all of it (offlineAccountTag).
type offlineAccountJSON struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Removed bool   `json:"removed"`
	// Offline: the device may keep a copy. If not, Reason says why and
	// Folders is empty.
	Offline bool                `json:"offline"`
	Reason  string              `json:"reason,omitempty"`
	Folders []offlineFolderJSON `json:"folders"`
}

type offlineFolderJSON struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Delimiter   *string `json:"delimiter"`
	UIDValidity uint32  `json:"uidValidity"`
}

type offlineAccountsJSON struct {
	Accounts []offlineAccountJSON `json:"accounts"`
}

// offlineAccountTagJSON names an account in the feed: with another tag, or
// another set of accounts, the device reads the accounts again.
type offlineAccountTagJSON struct {
	ID  int64  `json:"id"`
	Tag string `json:"tag"`
}

// offlineLocationJSON is the state of a location, the same in the walk and
// in the feed.
type offlineLocationJSON struct {
	ID           int64      `json:"id"`
	Account      int64      `json:"account"`
	Folder       int64      `json:"folder"`
	SHA256       string     `json:"sha256"`
	Size         int64      `json:"size"`
	UIDValidity  uint32     `json:"uidValidity"`
	UID          uint32     `json:"uid"`
	Flags        []string   `json:"flags"`
	InternalDate *time.Time `json:"internalDate"`
	SentAt       *time.Time `json:"sentAt"`
	SortAt       *time.Time `json:"sortAt"`
	GoneAt       *time.Time `json:"goneAt"`
	// Text and Envelope are store.OfflineLocation's; Envelope is null
	// without one.
	Text     string  `json:"text"`
	Envelope *string `json:"envelope"`
	// Annotation is store.OfflineLocation's: left out for a device without
	// the scope annotate, a pointer to nil (null) without tags and note.
	Annotation **string `json:"annotation,omitempty"`
}

// offlineRemovalJSON says that a location is gone, or not the user's.
type offlineRemovalJSON struct {
	ID      int64 `json:"id"`
	Removed bool  `json:"removed"` // always true
}

type offlineChangesJSON struct {
	Cursor    string                  `json:"cursor"`
	More      bool                    `json:"more"`
	LeaseDays int                     `json:"leaseDays"`
	Accounts  []offlineAccountTagJSON `json:"accounts"`
	// Changes are offlineLocationJSON and offlineRemovalJSON values, at
	// most one per location.
	Changes []any `json:"changes"`
}

type offlineLocationsJSON struct {
	Locations []offlineLocationJSON `json:"locations"`
	// After continues the walk; null at its end.
	After *string `json:"after"`
}

func offlineAccount(a store.OfflineAccount) offlineAccountJSON {
	out := offlineAccountJSON{
		ID: a.ID, Name: a.Name, Kind: string(a.Kind), Removed: a.Removed, Offline: !a.Blocked,
		Folders: make([]offlineFolderJSON, 0, len(a.Folders)),
	}
	if a.Blocked {
		out.Reason = offlineReasonGroup
	}
	for _, f := range a.Folders {
		out.Folders = append(out.Folders, offlineFolderJSON{ID: f.ID, Name: f.Name, Delimiter: f.Delimiter, UIDValidity: f.UIDValidity})
	}
	return out
}

// offlineAccountTag is a hash over the account as GET /api/offline/accounts
// sends it, so a field added there is in the tag too.
func offlineAccountTag(a offlineAccountJSON) (string, error) {
	b, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(append([]byte("account/1 "), b...))
	return base64.RawURLEncoding.EncodeToString(h[:16]), nil
}

func offlineLocation(l store.OfflineLocation) offlineLocationJSON {
	out := offlineLocationJSON{
		ID: l.ID, Account: l.AccountID, Folder: l.FolderID, SHA256: l.SHA256, Size: l.Size,
		UIDValidity: l.UIDValidity, UID: l.UID, Flags: l.Flags, InternalDate: l.InternalDate,
		SentAt: l.SentAt, SortAt: l.SortAt, GoneAt: l.GoneAt, Text: l.Text,
	}
	if out.Flags == nil {
		out.Flags = []string{}
	}
	if l.Envelope != "" {
		out.Envelope = &l.Envelope
	}
	if l.Annotation != nil {
		var v *string
		if *l.Annotation != "" {
			v = l.Annotation
		}
		out.Annotation = &v
	}
	return out
}

// handleOfflineAccounts is GET /api/offline/accounts: the own accounts
// with their folders. One that the customer group rules out is named with
// the reason, so that the app can say why it has no copy.
func (s *Server) handleOfflineAccounts(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.OfflineAccounts(r.Context(), userID(r))
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := offlineAccountsJSON{Accounts: make([]offlineAccountJSON, 0, len(list))}
	for _, a := range list {
		out.Accounts = append(out.Accounts, offlineAccount(a))
	}
	s.writeJSON(w, http.StatusOK, out)
}

// offlineFeed returns the feed, or answers 503 on a server without the
// key that seals its cursors.
func (s *Server) offlineFeed(w http.ResponseWriter, r *http.Request) *store.OfflineFeed {
	if s.sealer == nil {
		s.fail(w, r, http.StatusServiceUnavailable, "offline copies need ARCHIVUM_SECRET_KEY on the server", nil)
		return nil
	}
	return s.store.OfflineFeed(s.sealer, s.log)
}

// failOffline answers a failed page: 410 where the device starts again.
func (s *Server) failOffline(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrResyncRequired) {
		s.writeJSON(w, http.StatusGone, apiError{Error: store.ErrResyncRequired.Error(), Code: errResyncRequired})
		return
	}
	s.failStore(w, r, err)
}

// handleOfflineChanges is GET /api/offline/changes: what changed since the
// cursor, or a first cursor without one. leaseDays is how long the app
// keeps the copy open without a successful check
// (ARCHIVUM_DEVICE_OFFLINE_DAYS). The checks are not recorded one by one:
// they hold no mail content, and the device list shows the last one.
func (s *Server) handleOfflineChanges(w http.ResponseWriter, r *http.Request) {
	feed := s.offlineFeed(w, r)
	if feed == nil {
		return
	}
	page, err := feed.Changes(r.Context(), userID(r), currentDevice(r).ID, r.URL.Query().Get("cursor"))
	if err != nil {
		s.failOffline(w, r, err)
		return
	}
	out := offlineChangesJSON{
		Cursor: page.Cursor, More: page.More, LeaseDays: s.deviceOfflineDays,
		Accounts: make([]offlineAccountTagJSON, 0, len(page.Accounts)),
		Changes:  make([]any, 0, len(page.Locations)+len(page.Removed)),
	}
	for _, a := range page.Accounts {
		tag, err := offlineAccountTag(offlineAccount(a))
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
		out.Accounts = append(out.Accounts, offlineAccountTagJSON{ID: a.ID, Tag: tag})
	}
	for _, l := range page.Locations {
		out.Changes = append(out.Changes, offlineLocation(l))
	}
	for _, id := range page.Removed {
		out.Changes = append(out.Changes, offlineRemovalJSON{ID: id, Removed: true})
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleOfflineLocations is GET /api/offline/accounts/{id}/locations: the
// walk over an account's locations. Its first page is recorded as
// device.sync_start before it is sent; the server alone makes the after
// values, so no walk begins without the entry. An account outside the
// scope answers 404, as an unknown one does.
func (s *Server) handleOfflineLocations(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "not found", nil)
		return
	}
	feed := s.offlineFeed(w, r)
	if feed == nil {
		return
	}
	after := r.URL.Query().Get("after")
	page, err := feed.Walk(r.Context(), userID(r), currentDevice(r).ID, id, after)
	if err != nil {
		s.failOffline(w, r, err)
		return
	}
	out := offlineLocationsJSON{Locations: make([]offlineLocationJSON, 0, len(page.Locations))}
	for _, l := range page.Locations {
		out.Locations = append(out.Locations, offlineLocation(l))
	}
	if page.After != "" {
		out.After = &page.After
	}
	// Encoded first: no entry for a page that cannot be sent.
	body, err := encodeJSON(out)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	if after == "" {
		e := s.selfEntry(r, "device.sync_start")
		e.SetTarget(store.TargetAccount, strconv.FormatInt(page.Account.ID, 10), page.Account.Name)
		if !s.audit(w, r, e) {
			return
		}
	}
	s.writeJSON(w, http.StatusOK, body)
}
