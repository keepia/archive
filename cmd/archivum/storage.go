package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/store"
)

// Message stores after the upgrade (#35, part 3): the storage split, the
// separation of an account's storage from its group's, and the choice
// of the groups that wait for their deduplication setting.

func newStorageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "storage",
		Short: "Manage the storage split of shared messages",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "split",
		Short: "Queue the storage split and open separations again",
		Long: `Queue the storage split again, and the jobs of the separations that have not
finished: each starts afresh at once from its first message, with its
attempts reset, also one that waits for a retry; a running job runs once
more. A split that has not finished keeps the copies it counted. The split
copies every message that several message stores still share into each
further store; serve queues it at start while such a message exists. Run this after restoring files the split or a separation
skipped (status and verify name them), or after a split or separation job
failed. Written to the audit log as jobs.retry.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			split := store.SplitJob()
			split.RequeueIfRunning = true
			jobs := []store.NewJob{split}
			open, err := a.store.OpenSeparations(cmd.Context())
			if err != nil {
				return err
			}
			for _, s := range open {
				j := store.SeparateAccountJob(s.Account, s.To)
				j.RequeueIfRunning = true
				jobs = append(jobs, j)
			}
			e := cliInstance("jobs.retry")
			e.Detail("kind", store.JobStoreSplit)
			e.Detail("separations", len(open))
			if err := auditNow(cmd, a, e); err != nil {
				return err
			}
			if _, err := a.store.RestartStoreJobs(cmd.Context(), jobs); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "storage split queued, and %d open separation(s); %s status shows the progress\n", len(open), commandName())
			return nil
		},
	})
	return cmd
}

const separateLong = `Give the account its own message store, so that it can move to another
customer group. Until then, an account of a group that deduplicates, or of a
group that waits for its deduplication choice, shares its group's message
store and cannot leave the group. New mail goes into the account's own store
at once. A background job then moves each message only this account holds
into its store, keeping its archive number, and copies each message it
shares with other accounts of the group. No message is deleted; a moved
message's old file is removed after KEEPIA_ARCHIVE_RETENTION_FILE_GRACE.
status shows the progress. Written to the audit log as
account.storage_separate.`

func newUserSeparateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "separate NAME",
		Short: "Give each of the user's accounts on a group store its own message store",
		Long:  separateLong + "\n\nFor a user: every account the user owns that writes into its group's store.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, u, err := loadUser(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			accounts, err := a.store.GroupStoreAccountsOf(cmd.Context(), u.ID)
			if err != nil {
				return err
			}
			n := len(accounts)
			for _, acc := range accounts {
				if err := separateAccount(cmd, a, acc); err != nil {
					return err
				}
			}
			if n == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "user %q has no account on a group's message store; nothing to separate\n", u.Name)
			}
			return nil
		},
	}
}

func newAccountSeparateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "separate NAME",
		Short: "Give the account its own message store",
		Long:  separateLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			acc, err := findAccount(cmd, a, args[0])
			if err != nil {
				return err
			}
			return separateAccount(cmd, a, acc)
		},
	}
}

// separateAccount runs the store switch of one account and prints what
// it did.
func separateAccount(cmd *cobra.Command, a *app, acc *store.Account) error {
	out := cmd.OutOrStdout()
	_, err := a.store.SwitchStore(withCLIAudit(cmd, cliAccountTarget(cliTargeted("account.storage_separate"), acc)), acc.ID, store.SwitchSeparate)
	if errors.Is(err, store.ErrOwnStore) {
		fmt.Fprintf(out, "account %q already has its own message store\n", acc.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("account %q: %w", acc.Name, err)
	}
	fmt.Fprintf(out, "account %q has its own message store; its messages are separated in the background (%s status)\n", acc.Name, commandName())
	return nil
}

// choiceHint is the command a waiting group's choice is made with.
func choiceHint() string {
	return commandName() + " group set-deduplicate NAME on|off"
}

// storeStatusLines are the lines of status about message stores: the
// split's progress, each open separation and the groups that wait for
// their choice. None before the migrations of message stores.
func storeStatusLines(ctx context.Context, a *app) ([]string, error) {
	var lines []string
	sp, err := a.store.SplitStatus(ctx)
	if missingSchema(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if line := splitLine(sp); line != "" {
		lines = append(lines, line)
	}
	open, err := a.store.OpenSeparations(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range open {
		group := ""
		if s.GroupName != "" {
			group = fmt.Sprintf(" from group %q", s.GroupName)
		}
		what := "separation"
		if s.Reason == store.SwitchChoice {
			what = "separation (deduplication off)"
		}
		lines = append(lines, fmt.Sprintf("storage %s of account %q%s: %s messages examined, %s moved, %s copied, %s skipped, started %s",
			what, s.AccountName, group, digits(s.Examined), digits(s.Moves), digits(s.Copies), digits(s.Skipped), when(s.StartedAt)))
	}
	waiting, err := a.store.WaitingGroups(ctx)
	if err != nil {
		return nil, err
	}
	if line := waitingLine(waiting); line != "" {
		lines = append(lines, line)
	}
	return lines, nil
}

// contentStatusLines are the status lines of content encryption (#22,
// part 3a): one per open switch of an account, with its progress and why
// it waits, and a warning when the server logs statements with their
// parameters while an account's content is encrypted.
func contentStatusLines(ctx context.Context, a *app) ([]string, error) {
	runs, err := a.store.ContentCryptRuns(ctx)
	if missingSchema(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, r := range runs {
		lines = append(lines, contentRunLine(r))
	}
	inUse, err := a.store.ContentEncryptionInUse(ctx)
	if err != nil {
		return nil, err
	}
	if inUse {
		l, err := a.store.PostgresLogSettings(ctx)
		if err != nil {
			return nil, err
		}
		if l.LogsParameters() {
			lines = append(lines, postgresLogWarning(l))
		}
	}
	return lines, nil
}

// contentRunLine is the status line of an open switch.
func contentRunLine(r store.ContentRun) string {
	var b strings.Builder
	who := fmt.Sprintf("%q", r.AccountName)
	if r.OwnerName != "" {
		who = fmt.Sprintf("%q of %q", r.AccountName, r.OwnerName)
	}
	what := "encrypting"
	switch r.Direction {
	case "off":
		what = "decrypting"
	case store.ContentRunReseal:
		// After `encryption rekey`: sealing again under the new key.
		what = "resealing under the new content key"
	}
	fmt.Fprintf(&b, "content encryption of account %s: %s, %s of %s messages converted", who, what, digits(r.Done), digits(r.Total))
	if r.Moves > 0 {
		fmt.Fprintf(&b, ", %s moved from older stores", digits(r.Moves))
	}
	fmt.Fprintf(&b, ", started %s", when(r.StartedAt))
	switch r.Waiting {
	case store.ContentWaitSeparation:
		fmt.Fprintf(&b, "; waiting for the separation from the group's store (%s)", messageCount(r.WaitingRows))
		if r.SeparationSkip > 0 {
			fmt.Fprintf(&b, ": %s a missing or damaged file, run verify", messageCountHave(r.SeparationSkip))
		}
	case store.ContentWaitSplit:
		fmt.Fprintf(&b, "; waiting for the storage split (%s shared with other accounts)", messageCount(r.WaitingRows))
	case store.ContentWaitFile:
		fmt.Fprintf(&b, "; waiting: %s a missing or damaged file, run verify", messageCountHave(r.WaitingRows))
	case store.ContentWaitDeferred:
		fmt.Fprintf(&b, "; waiting for a deletion run or a message job (%s)", messageCount(r.WaitingRows))
	}
	return b.String()
}

// messageCount is "1 message" or "N messages".
func messageCount(n int64) string {
	if n == 1 {
		return "1 message"
	}
	return digits(n) + " messages"
}

// messageCountHave is "1 message has" or "N messages have".
func messageCountHave(n int64) string {
	if n == 1 {
		return "1 message has"
	}
	return digits(n) + " messages have"
}

// postgresLogWarning is the warning of status and of `account encrypt
// NAME on` when PostgreSQL logs statements with their parameters.
func postgresLogWarning(l store.PostgresLogging) string {
	return fmt.Sprintf("warning: PostgreSQL writes statements with their parameters to its log "+
		"(log_statement=%s, log_min_duration_statement=%s, log_min_duration_sample=%s, log_statement_sample_rate=%s, "+
		"log_transaction_sample_rate=%s, log_parameter_max_length=%s, log_parameter_max_length_on_error=%s); "+
		"the content of encrypted accounts can end up there in plaintext: set log_parameter_max_length=0 and "+
		"log_parameter_max_length_on_error=0", l.Statement, l.MinDuration, l.MinDurationSample, l.StatementSampleRate,
		l.TransactionSampleRate, l.ParameterMaxLength, l.ParameterMaxLengthOnError)
}

// missingSchema reports an error of a database the migrations of
// message stores have not reached yet.
func missingSchema(err error) bool {
	state, ok := store.SQLState(err)
	return ok && (state == "42P01" || state == "42703")
}

// splitLine is the status line of the storage split; empty before its
// first run.
func splitLine(sp store.SplitStatus) string {
	if sp.StartedAt == nil {
		return ""
	}
	var b strings.Builder
	if sp.Running() {
		pct := int64(100)
		if sp.RowsTotal > 0 {
			pct = min(100, sp.RowsExamined*100/sp.RowsTotal)
		}
		fmt.Fprintf(&b, "storage split: %d %% (%s of %s messages examined), %s copies, %s written, started %s",
			pct, digits(sp.RowsExamined), digits(sp.RowsTotal), digits(sp.Copies), humanBytes(sp.BytesWritten), when(*sp.StartedAt))
	} else {
		fmt.Fprintf(&b, "storage split: done %s, %s messages examined, %s copies, %s written",
			when(*sp.FinishedAt), digits(sp.RowsExamined), digits(sp.Copies), humanBytes(sp.BytesWritten))
	}
	if sp.Deferred > 0 {
		fmt.Fprintf(&b, ", %s deferred (a deletion run or a message job holds them)", digits(sp.Deferred))
	}
	if sp.Skipped > 0 {
		fmt.Fprintf(&b, ", %s skipped: files missing or damaged (%s verify names them; after restoring them: %s storage split)",
			digits(sp.Skipped), commandName(), commandName())
	}
	return b.String()
}

// waitingLine names the groups that wait for their deduplication choice;
// empty when none waits.
func waitingLine(groups []store.WaitingGroup) string {
	if len(groups) == 0 {
		return ""
	}
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.Name
	}
	return fmt.Sprintf("customer groups waiting for a deduplication choice: %s (%s)", strings.Join(names, ", "), choiceHint())
}

// warnWaitingGroups logs a warning naming the groups that wait for their
// deduplication choice, if any.
func warnWaitingGroups(ctx context.Context, st *store.Store, log *slog.Logger) {
	groups, err := st.WaitingGroups(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("cannot list the customer groups waiting for a deduplication choice", "err", err)
		}
		return
	}
	if len(groups) == 0 {
		return
	}
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.Name
	}
	log.Warn("customer groups wait for a deduplication choice; until then their accounts share one copy of a message",
		"groups", strings.Join(names, ", "), "command", choiceHint())
}

// waitingGroupsWarner repeats the warning at each tick (serve: every 24
// hours) until ctx ends.
func waitingGroupsWarner(ctx context.Context, st *store.Store, log *slog.Logger, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			warnWaitingGroups(ctx, st, log)
		}
	}
}

// digits writes n with thousands separators.
func digits(n int64) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// when is a time in the local zone.
func when(t time.Time) string {
	return t.Local().Format(time.DateTime)
}
