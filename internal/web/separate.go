package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/store"
)

// handleSeparateUserStorage is POST /api/users/{name}/separate-storage
// (#35, part 3): every account the user owns that writes into its
// group's message store gets a store of its own, and a background job
// separates its messages; afterwards the user can move to another group.
// Admins only, also for their own user. Each switch is audited as
// account.storage_separate. It answers the accounts it switched; none
// when every account already has its own store.
func (s *Server) handleSeparateUserStorage(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	u, err := s.store.GetUserByName(r.Context(), auth.NormalizeUserName(r.PathValue("name")))
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	accounts, err := s.store.GroupStoreAccountsOf(r.Context(), u.ID)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	separated := []string{}
	for _, a := range accounts {
		e := s.targetedEntry(r, "account.storage_separate")
		auditAccount(e, a)
		_, err := s.store.SwitchStore(withAudit(r, e), a.ID, store.SwitchSeparate)
		if errors.Is(err, store.ErrOwnStore) {
			continue // switched since the list was read
		}
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		separated = append(separated, a.Name)
	}
	if len(separated) > 0 {
		s.log.Info("account storage separated", "user", u.Name, "accounts", len(separated), "by", currentSession(r).UserName)
	}
	s.writeJSON(w, http.StatusOK, map[string][]string{"separated": separated})
}

// storageSplitJSON is the progress of the storage split in GET
// /api/status (admins): null before its first run.
type storageSplitJSON struct {
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt"`
	RowsTotal    int64      `json:"rowsTotal"`
	RowsExamined int64      `json:"rowsExamined"`
	Copies       int64      `json:"copies"`
	BytesWritten int64      `json:"bytesWritten"`
	Skipped      int64      `json:"skipped"`
	Deferred     int64      `json:"deferred"`
}

// separationJSON is an open separation in GET /api/status (admins): the
// account, its owner (null without one; the Change group dialog shows the
// progress of its user's) and its group.
type separationJSON struct {
	Account   string    `json:"account"`
	Owner     *string   `json:"owner"`
	Group     *string   `json:"group"`
	StartedAt time.Time `json:"startedAt"`
	Examined  int64     `json:"examined"`
	Moves     int64     `json:"moves"`
	Copies    int64     `json:"copies"`
	Skipped   int64     `json:"skipped"`
}

// storageStatus adds storageSplit and separations to the admin's status.
func (s *Server) storageStatus(r *http.Request, out map[string]any) error {
	sp, err := s.store.SplitStatus(r.Context())
	if err != nil {
		return err
	}
	var split *storageSplitJSON
	if sp.StartedAt != nil {
		split = &storageSplitJSON{StartedAt: *sp.StartedAt, FinishedAt: sp.FinishedAt, RowsTotal: sp.RowsTotal, RowsExamined: sp.RowsExamined,
			Copies: sp.Copies, BytesWritten: sp.BytesWritten, Skipped: sp.Skipped, Deferred: sp.Deferred}
	}
	open, err := s.store.OpenSeparations(r.Context())
	if err != nil {
		return err
	}
	seps := make([]separationJSON, len(open))
	for i, o := range open {
		seps[i] = separationJSON{Account: o.AccountName, StartedAt: o.StartedAt, Examined: o.Examined, Moves: o.Moves, Copies: o.Copies, Skipped: o.Skipped}
		if o.OwnerName != "" {
			u := o.OwnerName
			seps[i].Owner = &u
		}
		if o.GroupName != "" {
			g := o.GroupName
			seps[i].Group = &g
		}
	}
	out["storageSplit"] = split
	out["separations"] = seps
	return nil
}
