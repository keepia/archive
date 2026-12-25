package web

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/pklnx/archivum/internal/store"
)

// Device management (#184, part 2b): a user lists and revokes their own
// devices in the profile; an admin lists and revokes another user's on the
// user's page. Revoking needs no password: it only takes power away.
// These are session routes, not on the auditor allowlist, so an auditor's
// session gets 403 with auditor.denied, and an API key or a device token
// gets 403 from the gate.

// deviceJSON describes a device, never its tokens.
type deviceJSON struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Client     string     `json:"client"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	// LastFeedAt is the last successful check of the device's offline copy
	// (#245).
	LastFeedAt *time.Time `json:"lastFeedAt"`
	// ExpiresAt is the refresh token's expiry: without a refresh before,
	// the device ends then.
	ExpiresAt time.Time  `json:"expiresAt"`
	RevokedAt *time.Time `json:"revokedAt"`
	State     string     `json:"state"`
	// CopyLocked: the device is signed out, its offline copy is locked, and
	// DELETE can still request the copy's deletion. CopyDeletionRequested:
	// it was signed out so that the app deletes the copy.
	CopyLocked            bool `json:"copyLocked"`
	CopyDeletionRequested bool `json:"copyDeletionRequested"`
}

type devicesJSON struct {
	// Max is the number of active devices a user can have; only in the
	// own list.
	Max     int          `json:"max,omitempty"`
	Devices []deviceJSON `json:"devices"`
}

func devicesList(list []store.DeviceInfo, limit int) devicesJSON {
	out := devicesJSON{Max: limit, Devices: make([]deviceJSON, 0, len(list))}
	for _, d := range list {
		out.Devices = append(out.Devices, deviceJSON{
			ID: d.ID, Name: d.Name, Client: d.Client, Scopes: d.Scopes, CreatedAt: d.CreatedAt.UTC(),
			LastUsedAt: utcPtr(d.LastUsedAt), LastFeedAt: utcPtr(d.LastFeedAt), ExpiresAt: d.ExpiresAt.UTC(), RevokedAt: utcPtr(d.RevokedAt), State: d.State,
			CopyLocked: d.CopyLocked, CopyDeletionRequested: d.CopyDeletionRequested,
		})
	}
	return out
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// handleListOwnDevices is GET /api/profile/devices.
func (s *Server) handleListOwnDevices(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListDevices(r.Context(), userID(r))
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, devicesList(list, store.MaxDevices))
}

// handleRevokeOwnDevice is DELETE /api/profile/devices/{id}: another
// user's device answers 404, as an unknown one does. For a signed-out
// device with a locked offline copy it requests the copy's deletion.
func (s *Server) handleRevokeOwnDevice(w http.ResponseWriter, r *http.Request) {
	s.revokeDevice(w, r, userID(r), store.DeviceRevokedByUser)
}

// handleListUserDevices is GET /api/users/{name}/devices: admins only,
// 403 before any lookup.
func (s *Server) handleListUserDevices(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	list, err := s.store.ListDevices(r.Context(), u.ID)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, devicesList(list, 0))
}

// handleRevokeUserDevice is DELETE /api/users/{name}/devices/{id}: a
// device of that user only (404 otherwise); a locked offline copy as in
// handleRevokeOwnDevice.
func (s *Server) handleRevokeUserDevice(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	s.revokeDevice(w, r, u.ID, store.DeviceRevokedByAdmin)
}

// handleRevokeUserDevices is DELETE /api/users/{name}/devices: an admin
// signs out every device of the user, with the hooks' helper (delta note
// N2): it locks the user row and also cancels the sign-ins confirmed but
// not yet exchanged, so that none of them becomes a device afterwards.
// One device.revoke entry with reason admin counts them.
func (s *Server) handleRevokeUserDevices(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pathUser(w, r)
	if !ok {
		return
	}
	e := s.targetedEntry(r, "device.revoke")
	auditUser(e, u)
	e.Detail("reason", store.DeviceRevokedByAdmin)
	by := userID(r)
	n, err := s.store.RevokeUserDevices(withAudit(r, e), u.ID, &by, store.DeviceRevokedByAdmin)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("devices revoked", "user", u.Name, "devices", n, "by", currentSession(r).UserName)
	s.writeJSON(w, http.StatusOK, map[string]int64{"revoked": n})
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request, owner int64, reason string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "not found", nil)
		return
	}
	by := userID(r)
	e := s.targetedEntry(r, "device.revoke")
	d, err := s.store.RevokeDevice(withAudit(r, e), owner, id, &by, reason)
	if errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, "not found", nil)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("device revoked", "action", e.Action, "user", d.UserName, "device", d.ID, "reason", reason, "by", currentSession(r).UserName)
	w.WriteHeader(http.StatusNoContent)
}
