package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/timerange"
)

func newRetentionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retention",
		Short: "Manage retention rules (how long mail must be kept)",
		Long: `A retention rule says how many years the mail of an account, or of one
folder of it, must be kept, counted from the end of the year it was received
or sent in (§147 Abs. 4 AO). Without a rule, mail is kept for ever. When
several rules match a message, the longest wins, also across the accounts
of other users that hold the same message.

Rules alone delete nothing. Deletion is a reviewed run: "retention preview"
lists what may be deleted now, "retention show" shows it, "retention confirm"
deletes it. A message goes only when every location of it, in every user's
account, has a rule whose period ended and no legal hold. Its file is
removed after ARCHIVUM_RETENTION_FILE_GRACE (default 7 days), by the web
server or "retention sweep".`,
	}
	rule := &cobra.Command{Use: "rule", Short: "Add, list and remove retention rules"}
	rule.AddCommand(newRetentionRuleAddCmd(), newRetentionRuleListCmd(), newRetentionRuleRemoveCmd())
	cmd.AddCommand(rule, newRetentionPreviewCmd(), newRetentionShowCmd(), newRetentionConfirmCmd(),
		newRetentionCancelCmd(), newRetentionRunsCmd(), newRetentionSweepCmd())
	return cmd
}

func newRetentionRuleAddCmd() *cobra.Command {
	var account, folder, timeZone, note string
	var years int
	var force bool
	cmd := &cobra.Command{
		Use:   "add --account NAME --years N",
		Short: "Add a retention rule for an account or one of its folders",
		Long: `Add a rule that keeps the mail of an account (or of --folder, matched
exactly) for --years after the end of the year it was received or sent in,
in --time-zone. An account has at most one rule for all its folders and one
per folder. Rules are not changed; remove one and add another.

Periods under 6 years (business letters, §147 AO) need --force. Which
period applies is a legal question; check with your tax adviser.`,
		Example: `  archivum retention rule add --account work --years 8 --note "§147 AO, invoices by mail"
  archivum retention rule add --account work --folder Newsletter --years 1 --force`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if years < store.MinBusinessLetterYears && !force {
				return fmt.Errorf("%d years is shorter than the %d years for business letters (§147 AO); add --force if that is intended",
					years, store.MinBusinessLetterYears)
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			acc, err := findAccount(cmd, a, account)
			if err != nil {
				return err
			}
			e := cliAccountTarget(cliTargeted("retention.rule_add"), acc)
			e.Detail("years", years)
			e.Detail("time_zone", timeZoneOrDefault(timeZone))
			if folder != "" {
				e.Detail("folder", folder)
			}
			id, err := a.store.AddRetentionRule(withCLIAudit(cmd, e), store.NewRetentionRule{
				AccountID: acc.ID, Folder: folder, Years: years, TimeZone: timeZone, Note: note,
			})
			if err != nil {
				return err
			}
			where := fmt.Sprintf("account %q", acc.Name)
			if folder != "" {
				where = fmt.Sprintf("folder %q of account %q", folder, acc.Name)
				if ok, err := hasFolder(cmd, a, acc, folder); err == nil && !ok {
					fmt.Fprintf(cmd.ErrOrStderr(), "note: account %q has no folder %q yet; the rule applies once it exists\n", acc.Name, folder)
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "rule %d: %s keeps mail for %d years after the end of its year (%s)\n",
				id, where, years, timeZoneOrDefault(timeZone))
			return nil
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "the account (required)")
	cmd.Flags().String("user", "", userFlagHelp)
	cmd.Flags().StringVar(&folder, "folder", "", "only this folder of the account, matched exactly")
	cmd.Flags().IntVar(&years, "years", 0, "years after the end of the year of receipt (1 to 100, required)")
	cmd.Flags().StringVar(&timeZone, "time-zone", store.DefaultRetentionTimeZone, "time zone of the year end")
	cmd.Flags().StringVar(&note, "note", "", "why, for example the legal basis")
	cmd.Flags().BoolVar(&force, "force", false, "allow a period under 6 years")
	_ = cmd.MarkFlagRequired("account")
	_ = cmd.MarkFlagRequired("years")
	return cmd
}

func timeZoneOrDefault(tz string) string {
	if tz == "" {
		return store.DefaultRetentionTimeZone
	}
	return tz
}

// hasFolder reports whether acc has a folder with this name.
func hasFolder(cmd *cobra.Command, a *app, acc *store.Account, folder string) (bool, error) {
	if acc.OwnerID == nil {
		return true, nil
	}
	// The owner's own accounts only: a shared account may have the name.
	sc, err := a.store.OwnerScope(cmd.Context(), *acc.OwnerID)
	if err != nil {
		return false, err
	}
	accounts, err := a.store.ListAccountFolders(cmd.Context(), sc.Only(acc.ID))
	if err != nil {
		return false, err
	}
	for _, af := range accounts {
		for _, f := range af.Folders {
			if f.Name == folder {
				return true, nil
			}
		}
	}
	return false, nil
}

func newRetentionRuleListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the retention rules",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			rules, err := a.store.RetentionRules(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(rules) == 0 {
				fmt.Fprintln(out, "no retention rules: all mail is kept for ever")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tOWNER\tACCOUNT\tFOLDER\tYEARS\tTIME ZONE\tCREATED\tNOTE")
			for _, r := range rules {
				owner, folder, account := r.Owner, r.Folder, r.Account
				if owner == "" {
					owner = "-"
				}
				if folder == "" {
					folder = "(all)"
				}
				if r.AccountRemoved {
					account += " (removed)"
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", r.ID, owner, account, folder, r.Years, r.TimeZone,
					r.CreatedAt.Local().Format(time.DateOnly), r.Note)
			}
			return w.Flush()
		},
	}
}

func newRetentionRuleRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove ID",
		Short: "Remove a retention rule",
		Long: `Remove a rule. Mail it covered is then kept for ever, unless another rule
covers it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("rule ID %q is not a number", args[0])
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			e := cliTargeted("retention.rule_remove")
			if err := a.store.RemoveRetentionRule(withCLIAudit(cmd, e), id); errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no rule %d", id)
			} else if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "rule %d removed\n", id)
			return nil
		},
	}
}

func newHoldCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hold",
		Short: "Manage legal holds (no deletion of what they cover)",
		Long: `A legal hold stops the deletion of the mail it covers while it is active,
whatever the retention rules say: during a tax audit (Ablaufhemmung), a
lawsuit, or an investigation. Holds are released with a note, never
deleted.`,
	}
	cmd.AddCommand(newHoldAddCmd(), newHoldListCmd(), newHoldReleaseCmd())
	return cmd
}

func newHoldAddCmd() *cobra.Command {
	var reason, account, group, since, until string
	var filter store.HoldFilter
	var all bool
	cmd := &cobra.Command{
		Use:   "add NAME --reason TEXT",
		Short: "Add a legal hold",
		Long: `Add a hold. It keeps all mail of its user, account, group and period; every
one that is given must match:

  --user        mail in the user's accounts
  --account     mail in one account (with --user when the name is not unique)
  --group       mail in the accounts of the users of a customer group, also
                of users who join it later; a --user or --account must be
                in that group
  --since, --until
                mail whose Date header or received date falls in the period
                (YYYY-MM-DD in UTC, or RFC 3339); mail without a readable
                Date header counts as inside, and one day is added at each
                end
  --query, --sender, --recipient, --attachment, --has-attachment
                what the hold counts, marks and exports: mail that search
                finds, as the user who owns it sees it. It does not limit
                what the hold keeps from deletion.

Without user, account, group and period the hold keeps the whole archive,
also with a filter. Without a filter that needs --all.`,
		Example: `  archivum hold add "Tax audit 2026" --reason "Betriebsprüfung, letter of 2026-09-01" --account work --until 2024-01-01
  archivum hold add "Falcon dispute" --reason "lawsuit 12 O 345/26" --account work --since 2024-01-01 --until 2025-12-31 --query falcon
  archivum hold add "Meier audit" --reason "Betriebsprüfung Meier GmbH" --group "Meier GmbH"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			h := store.NewLegalHold{Name: args[0], Reason: reason}
			if !filter.IsZero() {
				h.Filter = &filter
			}
			if since != "" {
				t, err := parseAuditDate(since, false)
				if err != nil {
					return fmt.Errorf("--since: %w", err)
				}
				h.PeriodStart = &t
			}
			if until != "" {
				t, err := parseAuditDate(until, true)
				if err != nil {
					return fmt.Errorf("--until: %w", err)
				}
				h.PeriodEnd = &t
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			// Before the hold is added: its filter is matched right after.
			ar, err := openContentKeys(cmd.Context(), a, "hold add")
			if err != nil {
				return err
			}
			defer ar.Close()
			u, err := flagUser(cmd, a)
			if err != nil {
				return err
			}
			var acc *store.Account
			if account != "" {
				if acc, err = findAccount(cmd, a, account); err != nil {
					return err
				}
			}
			if group != "" {
				g, err := findGroup(cmd, a, group)
				if err != nil {
					return err
				}
				h.GroupID = &g.ID
			}
			// A hold naming a user, an account or a group is about them;
			// one naming none covers the instance and has no group (#470).
			e := cliInstance("hold.add")
			if u != nil || acc != nil || h.GroupID != nil {
				e = cliTargeted("hold.add")
			}
			if u != nil {
				h.OwnerID = &u.ID
				cliUserTarget(e, u)
			}
			if acc != nil {
				h.AccountID = &acc.ID
				cliAccountTarget(e, acc)
			}
			if h.OwnerID == nil && h.AccountID == nil && h.GroupID == nil && h.Filter == nil && h.PeriodStart == nil && h.PeriodEnd == nil && !all {
				return errors.New("a hold without --user, --account, --group and a period covers the whole archive; add --all if that is intended")
			}
			id, err := a.store.AddLegalHold(withCLIAudit(cmd, e), h)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "legal hold %d added\n", id)
			if h.Filter != nil {
				n, err := a.store.MatchLegalHolds(cmd.Context())
				if err != nil {
					return fmt.Errorf("the hold is added and keeps all mail in its scope, but its filter could not be matched: %w", err)
				}
				fmt.Fprintf(out, "search found %d message(s); the hold keeps all mail in its scope, not only these\n", n)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "why the mail is held (required)")
	cmd.Flags().String("user", "", "only mail in this user's accounts; also picks the account of --account")
	cmd.Flags().StringVar(&account, "account", "", "only mail in this account")
	cmd.Flags().StringVar(&group, "group", "", "only mail in the accounts of this customer group's users")
	cmd.Flags().StringVar(&since, "since", "", "only mail from this date on")
	cmd.Flags().StringVar(&until, "until", "", "only mail before the end of this date")
	cmd.Flags().StringVar(&filter.Query, "query", "", "filter: mail that search finds with this text; does not limit what is kept")
	cmd.Flags().StringVar(&filter.From, "sender", "", "filter: mail whose sender contains this; does not limit what is kept")
	cmd.Flags().StringVar(&filter.To, "recipient", "", "filter: mail whose To or Cc contains this; does not limit what is kept")
	cmd.Flags().StringVar(&filter.Attachment, "attachment", "", "filter: mail with an attachment whose name contains this; does not limit what is kept")
	cmd.Flags().BoolVar(&filter.HasAttachment, "has-attachment", false, "filter: mail with an attachment; does not limit what is kept")
	cmd.Flags().BoolVar(&all, "all", false, "allow a hold over the whole archive")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func newHoldListCmd() *cobra.Command {
	var released bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the active legal holds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			holds, err := a.store.LegalHolds(cmd.Context(), released)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(holds) == 0 {
				fmt.Fprintln(out, "no legal holds")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tSCOPE\tCREATED\tCREATED BY\tSTATE\tREASON")
			for _, h := range holds {
				state := "active"
				if h.ReleasedAt != nil {
					state = "released " + h.ReleasedAt.Local().Format(time.DateOnly) + ": " + h.ReleaseNote
				}
				by, err := holdCreator(cmd.Context(), a.store, &h)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", h.ID, h.Name, holdScope(&h), h.CreatedAt.Local().Format(time.DateOnly), by, state, h.Reason)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&released, "released", false, "also list released holds")
	return cmd
}

// holdCreator says who added a hold (#538): the web user who did, by
// their name; for a web user removed since, the name in the hold.add audit
// entry, marked "(removed)"; "cli" for the command line, which never sets
// created_by. Without either it is "unknown": the entry's audit partition
// is gone or the row was written by hand. The operator reviews filter
// holds that admins added in the web UI, and unknown ones like them.
func holdCreator(ctx context.Context, st *store.Store, h *store.LegalHold) (string, error) {
	if h.CreatedBy != "" {
		return h.CreatedBy, nil
	}
	e, err := st.LegalHoldAddEntry(ctx, h.ID, h.CreatedAt)
	if err != nil {
		return "", err
	}
	switch {
	case e == nil:
		return "unknown", nil
	case e.Actor == store.ActorCLI:
		return "cli", nil
	case e.Actor == store.ActorSession && e.UserName != "":
		return e.UserName + " (removed)", nil
	}
	return "unknown", nil
}

// holdScope describes what a hold covers.
func holdScope(h *store.LegalHold) string {
	var parts []string
	if h.Owner != "" {
		parts = append(parts, "user "+h.Owner)
	}
	if h.Account != "" {
		parts = append(parts, fmt.Sprintf("account %s (%s)", h.Account, h.AccountOwner))
	}
	if h.Group != "" {
		parts = append(parts, "group "+h.Group)
	}
	if h.PeriodStart != nil {
		parts = append(parts, "from "+timerange.In(*h.PeriodStart, time.UTC).Format(time.DateOnly))
	}
	if h.PeriodEnd != nil {
		parts = append(parts, "before "+timerange.In(*h.PeriodEnd, time.UTC).Format(time.DateOnly))
	}
	if f := h.Filter; f != nil {
		var terms []string
		for _, t := range []struct{ k, v string }{{"", f.Query}, {"from:", f.From}, {"to:", f.To}, {"attachment:", f.Attachment}} {
			if t.v != "" {
				terms = append(terms, t.k+strconv.Quote(t.v))
			}
		}
		if f.HasAttachment {
			terms = append(terms, "has:attachment")
		}
		match := "not matched yet"
		if h.MatchedAt != nil {
			match = fmt.Sprintf("%d matched", h.Matched)
			if h.ReleasedAt == nil {
				match += "; keeps its whole scope"
			}
		}
		parts = append(parts, fmt.Sprintf("filter %s (%s)", strings.Join(terms, " "), match))
	}
	if len(parts) == 0 {
		return "whole archive"
	}
	return strings.Join(parts, ", ")
}

func newHoldReleaseCmd() *cobra.Command {
	var note string
	cmd := &cobra.Command{
		Use:   "release ID --note TEXT",
		Short: "Release a legal hold",
		Long: `Release a hold: the mail it covered may be deleted again once its
retention period has ended. The hold stays listed with --released.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("hold ID %q is not a number", args[0])
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			e, err := cliHoldEntry(cmd, a, "hold.release", id)
			if err == nil {
				err = a.store.ReleaseLegalHold(withCLIAudit(cmd, e), id, nil, note)
			}
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no legal hold %d", id)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "legal hold %d released\n", id)
			return nil
		},
	}
	cmd.Flags().StringVar(&note, "note", "", "why it is released (required)")
	_ = cmd.MarkFlagRequired("note")
	return cmd
}

// retentionStatus is the retention line of status.
func retentionStatus(cmd *cobra.Command, a *app) (string, error) {
	c, err := a.store.RetentionCounts(cmd.Context())
	if err != nil {
		return "", err
	}
	d, err := a.store.DeletionCounts(cmd.Context())
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf("retention: %d rule(s), %d active legal hold(s)", c.Rules, c.ActiveHolds)
	if c.Rules == 0 && c.ActiveHolds == 0 {
		line = "retention: no rules (all mail is kept for ever)"
	}
	if d.OpenRun != 0 {
		line += fmt.Sprintf(", deletion run %d open", d.OpenRun)
	}
	p, err := a.store.OpenAccountPurge(cmd.Context())
	if err != nil {
		return "", err
	}
	if p != nil {
		line += fmt.Sprintf(", purge %d of account %q open", p.ID, p.Account)
	}
	if d.PendingFiles > 0 {
		line += fmt.Sprintf(", %d file(s) of deleted messages to remove", d.PendingFiles)
	}
	return line, nil
}

// startRetention starts the retention job of serve (resuming confirmed
// deletion runs and account purges, removing the files of deleted
// messages) and returns a
// function that stops it.
func startRetention(ctx context.Context, a *app, blobs *blobstore.Store, log *slog.Logger) (r *archive.Retention, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r = &archive.Retention{Store: a.store, Blobs: blobs, Grace: a.cfg.RetentionFileGrace, Logger: log}
	go func() {
		r.Run(ctx)
		close(done)
	}()
	return r, func() {
		cancel()
		<-done
	}
}

// cliHoldEntry starts the entry of a change to hold id: targeted at the
// account, the user or the group the hold names, as hold.add was, or
// instance-level for a hold that names none of them (#470). ErrNotFound
// for an unknown hold.
func cliHoldEntry(cmd *cobra.Command, a *app, action string, id int64) (*store.AuditEntry, error) {
	scope, err := a.store.LegalHoldScope(cmd.Context(), id)
	if err != nil {
		return nil, err
	}
	switch {
	case scope.AccountID != nil:
		acc, err := a.store.GetAccount(cmd.Context(), *scope.AccountID)
		if err != nil {
			return nil, err
		}
		return cliAccountTarget(cliTargeted(action), acc), nil
	case scope.OwnerID != nil:
		u, err := a.store.GetUserByID(cmd.Context(), *scope.OwnerID)
		if err != nil {
			return nil, err
		}
		return cliUserTarget(cliTargeted(action), u), nil
	case scope.GroupID != nil:
		// The store records it under the group.
		return cliTargeted(action), nil
	}
	return cliInstance(action), nil
}
