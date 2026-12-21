package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/csvsafe"
	"github.com/pklnx/archivum/internal/store"
)

// cliTargeted starts the audit entry of a command about a user, an account
// or a group, recorded under that one's customer group (#470).
func cliTargeted(action string) *store.AuditEntry {
	return cliEntry(store.TargetedEntry(store.ActorCLI, action))
}

// cliInstance starts the audit entry of a command that works on the
// instance (maintenance, deletion runs, holds without owner or account):
// it has no group. Commands never act as a user, so there is no self
// entry.
func cliInstance(action string) *store.AuditEntry {
	return cliEntry(store.InstanceEntry(store.ActorCLI, action))
}

// cliEntry fills in who ran a command. Commands have no user, IP or user
// agent; the operating system user and ARCHIVUM_OPERATOR (set by ./archivum
// to the host user) say who ran it. Neither is verified: whoever runs the
// command holds the database password.
func cliEntry(e *store.AuditEntry) *store.AuditEntry {
	if u, err := user.Current(); err == nil && u.Username != "" {
		e.Detail("os_user", u.Username)
	} else {
		e.Detail("os_user", strconv.Itoa(os.Getuid()))
	}
	if op := strings.TrimSpace(config.Getenv(config.EnvOperator)); op != "" {
		e.Detail("operator", op)
	}
	return e
}

// withCLIAudit returns cmd's context with e to be written by the next store
// transaction, together with the change it describes.
func withCLIAudit(cmd *cobra.Command, e *store.AuditEntry) context.Context {
	return store.WithAudit(cmd.Context(), e)
}

// auditNow writes e before a command reads or writes mail. A command that
// cannot record what it does does not do it.
func auditNow(cmd *cobra.Command, a *app, e *store.AuditEntry) error {
	if err := a.store.Audit(cmd.Context(), *e); err != nil {
		return fmt.Errorf("%w; nothing was done", err)
	}
	return nil
}

func cliUserTarget(e *store.AuditEntry, u *store.User) *store.AuditEntry {
	e.SetTarget(store.TargetUser, strconv.FormatInt(u.ID, 10), u.Name)
	return e
}

func cliAccountTarget(e *store.AuditEntry, acc *store.Account) *store.AuditEntry {
	e.SetTarget(store.TargetAccount, strconv.FormatInt(acc.ID, 10), acc.Name)
	return e
}

// accountChangeFields names what a change sets, never the values.
func accountChangeFields(c store.AccountChange) []string {
	var out []string
	if c.Name != nil {
		out = append(out, "name")
	}
	if c.Connection != nil {
		out = append(out, "host", "port", "tls", "username", "password")
	} else if c.PasswordEnc != nil {
		out = append(out, "password")
	}
	if c.Folders != nil {
		out = append(out, "included_folders", "excluded_folders")
	}
	if c.Enabled != nil {
		out = append(out, "enabled")
	}
	if c.SyncInterval != nil {
		out = append(out, "sync_interval")
	}
	return out
}

// auditMonthsAhead is how many months of audit log partitions every command
// keeps ready beyond the current one, so that installs without serve get
// them too.
const auditMonthsAhead = 1

func ensureAuditPartitions(ctx context.Context, st *store.Store) {
	if _, err := st.EnsureAuditPartitions(ctx, auditMonthsAhead); err != nil && !errors.Is(err, store.ErrNotMigrated) {
		fmt.Fprintln(os.Stderr, "warning: cannot create audit log partitions:", err)
	}
}

func newAuditCmd() *cobra.Command {
	var (
		since, until, userName, groupName, format, out string
		actions                                        []string
		withoutGroup                                   bool
		groupID                                        int64
	)
	cmd := &cobra.Command{
		Use:   "audit --since DATE --format csv|jsonl [--out FILE]",
		Short: "Write the audit log of a period as CSV or JSON lines",
		Long: `Write the audit log entries of a period, oldest first, to stdout or FILE.

DATE is YYYY-MM-DD (midnight UTC) or RFC 3339. --until is exclusive; a plain
date includes that day. --action takes a group (login, search, read,
export, accounts, users, profile, api_keys, devices, sync, retention,
auditor) or an action such as message.open, and is repeatable. --user selects the entries of a current
user. --group selects the entries recorded under a customer group;
--group-id selects them by the group's id, also of a group since removed
(its entries keep the id, the group_id column); --without-group selects
the entries without a group: from before 1.4.0, or instance-level work such
as deletion runs, backups and maintenance.

The export itself is recorded as audit.export. FILE must not exist; it is
written with mode 0600 and appears when it is complete. In CSV, a cell that
starts with =, +, -, @, a tab or a carriage return gets a leading ' so that
spreadsheets do not run it as a formula.`,
		Example: `  archivum audit --since 2026-01-01 --format csv --out /data/audit-2026.csv
  archivum audit --since 2026-10-01 --until 2026-10-31 --user alice --action read --format jsonl
  archivum audit --since 2026-01-01 --group "Meier GmbH" --format csv --out /data/audit-meier.csv`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "csv" && format != "jsonl" {
				return fmt.Errorf("--format must be csv or jsonl, got %q", format)
			}
			from, err := parseAuditDate(since, false)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			to := time.Now().Add(time.Minute)
			if until != "" {
				if to, err = parseAuditDate(until, true); err != nil {
					return fmt.Errorf("--until: %w", err)
				}
			}
			if !from.Before(to) {
				return errors.New("--since must be before --until")
			}
			if _, err := store.AuditActionPatterns(actions); err != nil {
				return fmt.Errorf("--action: %w", err)
			}
			if n := btoi(groupName != "") + btoi(groupID != 0) + btoi(withoutGroup); n > 1 {
				return errors.New("--group, --group-id and --without-group exclude each other")
			}
			if groupID < 0 {
				return fmt.Errorf("--group-id must be a group id, got %d", groupID)
			}
			if out != "" {
				if _, err := os.Lstat(out); err == nil {
					return fmt.Errorf("%s exists; choose a new file", out)
				} else if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			f := store.AuditFilter{Since: from, Until: to, Actions: actions}
			e := cliInstance("audit.export")
			e.Detail("format", format)
			e.Detail("since", from.UTC().Format(time.RFC3339))
			e.Detail("until", to.UTC().Format(time.RFC3339))
			if len(actions) > 0 {
				e.Detail("actions", actions)
			}
			if out != "" {
				e.Detail("out", out)
			}
			if userName != "" {
				u, err := a.store.GetUserByName(cmd.Context(), auth.NormalizeUserName(userName))
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("user %q not found", auth.NormalizeUserName(userName))
				}
				if err != nil {
					return err
				}
				f.UserID = &u.ID
				cliUserTarget(e, u)
			}
			if groupName != "" {
				g, err := a.store.GetGroupByName(cmd.Context(), groupName)
				if errors.Is(err, store.ErrUnknownGroup) {
					return fmt.Errorf("group %q not found", strings.TrimSpace(groupName))
				}
				if err != nil {
					return err
				}
				f.GroupID = &g.ID
				e.Detail("group", g.Name)
				e.Detail("group_id", g.ID)
			}
			if groupID != 0 {
				// A removed group's id still selects its entries (#470).
				known, err := a.store.AuditGroupKnown(cmd.Context(), groupID)
				if err != nil {
					return err
				}
				if !known {
					return fmt.Errorf("group id %d not found: no group and no entry has it", groupID)
				}
				f.GroupID = &groupID
				e.Detail("group_id", groupID)
			}
			if withoutGroup {
				f.NoGroup = true
				e.Detail("without_group", true)
			}
			if err := auditNow(cmd, a, e); err != nil {
				return err
			}
			if out == "" {
				return writeAudit(cmd.Context(), a.store, f, format, os.Stdout)
			}
			return writeNewFile(out, func(w io.Writer) error {
				return writeAudit(cmd.Context(), a.store, f, format, w)
			})
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "the first day (required)")
	cmd.Flags().StringVar(&until, "until", "", "the end, exclusive; a plain date includes that day (default: now)")
	cmd.Flags().StringVar(&userName, "user", "", "only this user's entries")
	cmd.Flags().StringVar(&groupName, "group", "", "only the entries of this customer group")
	cmd.Flags().Int64Var(&groupID, "group-id", 0, "only the entries of the customer group with this id, also of a removed one")
	cmd.Flags().BoolVar(&withoutGroup, "without-group", false, "only the entries without a customer group (before 1.4.0, or instance-level)")
	cmd.Flags().StringArrayVar(&actions, "action", nil, "only these actions or groups (repeatable)")
	cmd.Flags().StringVar(&format, "format", "", "csv or jsonl (required)")
	cmd.Flags().StringVar(&out, "out", "", "write to this new file instead of stdout")
	_ = cmd.MarkFlagRequired("since")
	_ = cmd.MarkFlagRequired("format")
	return cmd
}

// parseAuditDate parses YYYY-MM-DD (midnight UTC) or RFC 3339. As an end, a
// plain date means the end of that day.
func parseAuditDate(v string, end bool) (time.Time, error) {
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

// auditJSON is one entry in JSON lines, with the fields of the web API.
type auditJSON struct {
	ID        int64            `json:"id"`
	At        time.Time        `json:"at"`
	Actor     string           `json:"actor"`
	UserID    *int64           `json:"userId"`
	User      string           `json:"user,omitempty"`
	APIKey    string           `json:"apiKey,omitempty"` // the name of the API key
	Device    string           `json:"device,omitempty"` // the name of the device
	Action    string           `json:"action"`
	Target    *auditTargetJSON `json:"target"`
	ClientIP  string           `json:"clientIp,omitempty"`
	UserAgent string           `json:"userAgent,omitempty"`
	Details   json.RawMessage  `json:"details"`
	// GroupID: the customer group the entry is recorded under (#470);
	// missing for entries without one.
	GroupID *int64 `json:"groupId,omitempty"`
}

type auditTargetJSON struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// auditCSVHeader: new columns go at the end, so that existing columns keep
// their place for scripts that read them by position.
var auditCSVHeader = []string{"at", "actor", "user_id", "user_name", "api_key_name", "action",
	"target_type", "target_id", "target_name", "client_ip", "user_agent", "details", "group_id", "device_name"}

func writeAudit(ctx context.Context, st *store.Store, f store.AuditFilter, format string, w io.Writer) error {
	if format == "jsonl" {
		enc := json.NewEncoder(w)
		return st.ExportAudit(ctx, f, func(r store.AuditRecord) error {
			j := auditJSON{
				ID: r.ID, At: r.At.UTC(), Actor: r.Actor, UserID: r.UserID, User: r.UserName, APIKey: r.APIKeyName,
				Device: r.DeviceName, Action: r.Action, ClientIP: r.ClientIP, UserAgent: r.UserAgent, Details: r.Details, GroupID: r.GroupID,
			}
			if r.TargetType != "" {
				j.Target = &auditTargetJSON{Type: r.TargetType, ID: r.TargetID, Name: r.TargetName}
			}
			return enc.Encode(j) //nolint:gosec // apiKey is the key's name, never the key
		})
	}
	cw := csv.NewWriter(w)
	if err := cw.Write(auditCSVHeader); err != nil {
		return err
	}
	err := st.ExportAudit(ctx, f, func(r store.AuditRecord) error {
		userID := ""
		if r.UserID != nil {
			userID = strconv.FormatInt(*r.UserID, 10)
		}
		groupID := ""
		if r.GroupID != nil {
			groupID = strconv.FormatInt(*r.GroupID, 10)
		}
		row := []string{r.At.UTC().Format(time.RFC3339Nano), r.Actor, userID, r.UserName, r.APIKeyName, r.Action,
			r.TargetType, r.TargetID, r.TargetName, r.ClientIP, r.UserAgent, string(r.Details), groupID, r.DeviceName}
		for i, c := range row {
			row[i] = csvsafe.Cell(c)
		}
		return cw.Write(row)
	})
	if err != nil {
		return err
	}
	cw.Flush()
	return cw.Error()
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// writeNewFile writes path, which must not exist, through a temporary file
// in the same directory with mode 0600, and renames it when write succeeded.
func writeNewFile(path string, write func(io.Writer) error) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.partial")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = write(tmp); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if _, err = os.Lstat(path); err == nil {
		return fmt.Errorf("%s appeared meanwhile; not overwritten", path)
	}
	return os.Rename(tmp.Name(), path)
}
