package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/oauth"
	"github.com/pklnx/archivum/internal/store"
)

type app struct {
	cfg   *config.Config
	store *store.Store
}

// openApp opens the database for a command. It refuses while the database
// needs a one-time index rebuild (see checkIndexRebuild), and while its
// schema does not match this binary: migrations pending, or a newer
// version migrated it (exit code 4, #396).
func openApp(ctx context.Context) (*app, error) { return openAppChecked(ctx, openNormal) }

// openAppSchemaWarn is openApp for `backup` and `status`: a schema that does
// not match is only a warning, so that the backup before an upgrade and a
// look at the instance still work.
func openAppSchemaWarn(ctx context.Context) (*app, error) { return openAppChecked(ctx, openSchemaWarn) }

// openAppForMigrate opens the database without the index rebuild check and
// without touching it, for `migrate` and `migrate down` (which take the
// migration lock first and then run the rebuild or its check before they
// create the audit log partitions) and the read-only `migrate status`. Its
// connections let the server end a statement soon after the command was
// killed (store.ForMigrations).
func openAppForMigrate(ctx context.Context) (*app, error) {
	return openAppChecked(ctx, openForMigrate, store.ForMigrations())
}

// openMode says which checks openAppChecked runs.
type openMode int

const (
	// openNormal: the index rebuild check, the schema check, which
	// refuses, and the audit log partitions.
	openNormal openMode = iota
	// openSchemaWarn: the same, but the schema check only warns.
	openSchemaWarn
	// openForMigrate: none of them.
	openForMigrate
)

func openAppChecked(ctx context.Context, mode openMode, opts ...store.Option) (*app, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return openAppConfig(ctx, cfg, mode, opts...)
}

// openAppConfig is openAppChecked with the configuration already loaded.
func openAppConfig(ctx context.Context, cfg *config.Config, mode openMode, opts ...store.Option) (*app, error) {
	st, err := store.Open(ctx, cfg.DatabaseURL, opts...)
	if err != nil {
		return nil, err
	}
	if mode != openForMigrate {
		// Before anything else touches the database.
		if err := checkIndexRebuild(ctx, st); err != nil {
			st.Close()
			return nil, err
		}
		if err := checkSchema(ctx, st, mode); err != nil {
			st.Close()
			return nil, err
		}
		ensureAuditPartitions(ctx, st)
	}
	return &app{cfg: cfg, store: st}, nil
}

// checkSchema refuses (openNormal) or warns (openSchemaWarn) when the
// database's schema does not match this binary (#396, step 4). It does
// not wait for a running migrate.
func checkSchema(ctx context.Context, st *store.Store, mode openMode) error {
	state, err := st.SchemaState(ctx)
	if err != nil {
		return err
	}
	err = schemaError(state, false)
	if err != nil && mode == openSchemaWarn {
		fmt.Fprintln(os.Stderr, "warning:", err)
		return nil
	}
	return err
}

// checkIndexRebuild refuses while the database was created by the
// postgres:18-alpine image and its indexes were not rebuilt for the
// current collation: lookups and unique checks through text indexes can
// miss rows until then. `migrate` runs the rebuild.
func checkIndexRebuild(ctx context.Context, st *store.Store) error {
	c, err := st.Collation(ctx)
	if err != nil {
		return err
	}
	if !c.NeedsIndexRebuild() {
		return nil
	}
	return fmt.Errorf("the database needs a one-time index rebuild: run %s migrate first (%s; see docs/guide/operations.md)",
		commandName(), c.Reason())
}

// indexRebuildNotice is printed before migrate rebuilds the indexes.
func indexRebuildNotice(c store.CollationState) string {
	return fmt.Sprintf("rebuilding all database indexes once (%s; this is not `reindex`, see docs/guide/operations.md) ...", c.Reason())
}

func (a *app) close() { a.store.Close() }

func newMigrateCmd() *cobra.Command {
	runUp := func(cmd *cobra.Command, _ []string) error {
		a, err := openAppForMigrate(cmd.Context())
		if err != nil {
			return err
		}
		defer a.close()
		// The whole command runs under the migration lock: a second
		// migrate waits until this one is done.
		unlock, err := lockMigrations(cmd, a.store)
		if err != nil {
			return err
		}
		defer unlock()
		// The start-up guard of serve and worker: an empty database next
		// to the archive's messages is not this archive's (#585, part 7).
		if err := checkArchiveDatabase(cmd.Context(), a.store, a.cfg.DataDir); err != nil {
			return err
		}
		// The same sequence as serve and worker at start; unlike them,
		// migrate also runs a migration again that failed before
		// (the failure record), and clears the record when it passes.
		return applyMigrations(cmd.Context(), a.store, a.cfg, func(line string) {
			fmt.Fprintln(cmd.OutOrStdout(), line)
		})
	}
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Manage database schema migrations (default: apply all pending)",
		Args:  cobra.NoArgs,
		RunE:  runUp,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "up",
			Short: "Apply all pending migrations",
			Args:  cobra.NoArgs,
			RunE:  runUp,
		},
		newMigrateDownCmd(),
		newMigrateStatusCmd(),
	)
	return cmd
}

// lockMigrations takes the migration lock for a migrate command (see
// store.LockMigrations). While another migrate holds it, it says so and
// waits; Ctrl-C ends the wait. It also makes the command say so when it
// later waits for goose's lock (gooseLockWaitMessage).
func lockMigrations(cmd *cobra.Command, st *store.Store) (unlock func(), err error) {
	st.SetGooseLockWait(func(h store.GooseLockHolder) {
		fmt.Fprintln(cmd.OutOrStdout(), gooseLockWaitMessage(h))
	})
	return st.LockMigrations(cmd.Context(), func() {
		fmt.Fprintln(cmd.OutOrStdout(), "another migrate is running; waiting for it (Ctrl-C to stop) ...")
	})
}

// gooseLockWaitMessage is what migrate and migrate down say when they wait
// for goose's lock although they hold the command lock (#253). It does not
// claim who the holder is: usually a statement of a killed migrate, but it
// may be a running migrate of an older version without the command lock,
// or an idle session. It never shows the holder's query, which another
// role cannot see.
func gooseLockWaitMessage(h store.GooseLockHolder) string {
	if h.PID == 0 {
		return "waiting for goose's migration lock ..."
	}
	const prefix = "waiting for goose's migration lock, held by database backend %d"
	switch h.State {
	case "active", "":
		// Active, or not visible to this role: most likely the
		// statement of a killed migrate.
		var active string
		if h.State == "active" {
			active = fmt.Sprintf(" (active for %s)", h.ActiveFor.Round(time.Second))
		}
		return fmt.Sprintf(prefix+"%s: usually a statement of an earlier migrate that was stopped, which ends shortly; "+
			"if no migrate is running anywhere, it can be stopped with SELECT pg_cancel_backend(%[1]d), "+
			"or with SELECT pg_terminate_backend(%[1]d) if it is idle", h.PID, active)
	default:
		// Idle (or idle in transaction): no statement runs that would
		// end; cancelling does nothing.
		return fmt.Sprintf(prefix+" (%s): a session holds it and releases it when it ends or unlocks; "+
			"if no migrate is running anywhere, it can be stopped with SELECT pg_terminate_backend(%[1]d)", h.PID, h.State)
	}
}

func newMigrateDownCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "down",
		Short: "Roll back the most recent migration (may delete data)",
		Long: `Roll back the most recently applied migration.

Rolling back usually drops tables or columns and the data in them. Archived
.eml files on disk are not touched. Back up the database first. Intended for
development; in production, prefer restoring a backup.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !yes {
				return errors.New("refusing to roll back without --yes (this may delete data)")
			}
			a, err := openAppForMigrate(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			// The lock comes before anything else touches the database:
			// while a first migrate rebuilds the indexes, down waits for it
			// instead of refusing. Then the checks openApp runs.
			unlock, err := lockMigrations(cmd, a.store)
			if err != nil {
				return err
			}
			defer unlock()
			if err := checkIndexRebuild(cmd.Context(), a.store); err != nil {
				return err
			}
			ensureAuditPartitions(cmd.Context(), a.store)
			rolledBack, err := a.store.MigrateDown(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Println("rolled back", rolledBack)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm that data may be deleted")
	return cmd
}

func newMigrateStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show applied and pending migrations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openAppForMigrate(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			statuses, err := a.store.MigrationStatus(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "MIGRATION\tSTATE\tAPPLIED AT")
			for _, st := range statuses {
				state, at := "pending", "-"
				if st.Applied {
					state, at = "applied", st.AppliedAt.Local().Format(time.DateTime)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", st.Path, state, at)
			}
			return w.Flush()
		},
	}
}

func newKeygenCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "keygen",
		Short: "Generate a random secret key for " + config.EnvSecretKey + " (not the attestation key, see attest keygen)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			key, err := crypto.GenerateKey()
			if err != nil {
				return err
			}
			fmt.Println(key)
			return nil
		},
	}
}

func newAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "account",
		Short: "Manage IMAP and smtp accounts",
	}
	cmd.AddCommand(
		newAccountAddCmd(),
		newAccountAddSMTPCmd(),
		newAccountSMTPAddressesCmd(),
		newAccountSMTPSecretCmd(),
		newAccountFillCmd(),
		newAccountListCmd(),
		newAccountFoldersCmd(),
		newAccountSetFoldersCmd(),
		newAccountSetScheduleCmd(),
		newAccountSetPasswordCmd(),
		newAccountRenameCmd(),
		newAccountEncryptCmd(),
		newAccountEnableCmd(true),
		newAccountEnableCmd(false),
		newAccountRemoveCmd(),
		newAccountPurgeCmd(),
		newAccountMoveCmd(),
		newAccountSeparateCmd(),
		newAccountAccessCmd(),
		newAccountAccessRemoveCmd(),
	)
	cmd.PersistentFlags().String("user", "", userFlagHelp)
	return cmd
}

func newAccountAddCmd() *cobra.Command {
	var (
		acc           store.Account
		tlsMode       string
		passwordStdin bool
		skipCheck     bool
	)
	cmd := &cobra.Command{
		Use:   "add NAME",
		Short: "Add an IMAP account",
		Long: `Add an IMAP account. The password is read from the terminal (or from stdin
with --password-stdin) and stored encrypted with ` + config.EnvSecretKey + `.
The login is verified before the account is saved unless --skip-check is set.`,
		Example: `  archivum account add private --host imap.example.com --username me@example.com
  archivum account add gmail --host imap.gmail.com --username me@example.com \
      --include "[Gmail]/All Mail" --include "[Gmail]/Sent Mail"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			acc.Name = args[0]
			acc.TLSMode = store.TLSMode(tlsMode)
			acc.Enabled = true
			switch acc.TLSMode {
			case store.TLSModeTLS, store.TLSModeSTARTTLS, store.TLSModeNone:
			default:
				return fmt.Errorf("invalid --tls %q (use tls, starttls or none)", tlsMode)
			}
			if acc.Port == 0 {
				acc.Port = 993
				if acc.TLSMode != store.TLSModeTLS {
					acc.Port = 143
				}
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			sealer, err := a.cfg.Sealer()
			if err != nil {
				return err
			}
			// Fail on an unclear owner before asking for the password.
			if _, err := newOwner(cmd, a); err != nil {
				return err
			}
			password, err := readPassword(passwordStdin, "IMAP password for "+acc.Username+": ")
			if err != nil {
				return err
			}
			var folders []imapsync.Folder
			if !skipCheck {
				fmt.Fprintf(os.Stderr, "checking login at %s:%d ...\n", acc.Host, acc.Port)
				folders, err = checkLogin(cmd.Context(), a.cfg, &acc, password)
				if err != nil {
					return fmt.Errorf("login check failed (use --skip-check to save anyway): %w", err)
				}
				fmt.Fprintf(os.Stderr, "login ok, %d folders found\n", len(folders))
			}
			if acc.OwnerID, err = newOwner(cmd, a); err != nil {
				return err
			}
			seal := func(id int64) ([]byte, error) { return archive.SealPassword(sealer, id, password) }
			e := cliTargeted("account.add")
			e.SetTarget(store.TargetAccount, "", acc.Name) // the ID is set when it exists
			e.Detail("kind", string(store.KindIMAP))
			if err := a.store.CreateAccountSealed(withCLIAudit(cmd, e), &acc, seal); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("an account named %q already exists for this user (removed accounts keep their name)", acc.Name)
				}
				return err
			}
			fmt.Printf("account %q added\n", acc.Name)
			printExclusionHint(&acc, folders)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&acc.Host, "host", "", "IMAP server host name (required)")
	f.IntVar(&acc.Port, "port", 0, "IMAP port (default 993 for tls, 143 otherwise)")
	f.StringVar(&tlsMode, "tls", "tls", "connection security: tls, starttls or none")
	f.StringVar(&acc.Username, "username", "", "IMAP user name (required)")
	f.StringArrayVar(&acc.IncludedFolders, "include", nil, "only archive these folders (repeatable; default: all)")
	f.StringArrayVar(&acc.ExcludedFolders, "exclude", nil, "skip these folders (repeatable)")
	f.BoolVar(&passwordStdin, "password-stdin", false, "read the password from stdin")
	f.BoolVar(&skipCheck, "skip-check", false, "do not verify the login before saving")
	_ = cmd.MarkFlagRequired("host")
	_ = cmd.MarkFlagRequired("username")
	return cmd
}

// checkLogin is the login check of the web server (Syncer.CheckLogin),
// with the configured IMAP limits.
func checkLogin(ctx context.Context, cfg *config.Config, acc *store.Account, password string) ([]imapsync.Folder, error) {
	return (&archive.Syncer{IMAP: imapSettings(cfg)}).CheckLogin(ctx, acc, password)
}

// printExclusionHint suggests excluding junk and trash folders that the
// account's filters would still archive.
func printExclusionHint(acc *store.Account, folders []imapsync.Folder) {
	fmt.Print(exclusionHint(acc, folders))
}

func exclusionHint(acc *store.Account, folders []imapsync.Folder) string {
	suggest := archive.SuggestExclusions(folders, acc.IncludedFolders, acc.ExcludedFolders)
	if len(suggest) == 0 {
		return ""
	}
	args := []string{commandName(), "account", "set-folders", shellQuote(acc.Name)}
	for _, f := range acc.IncludedFolders {
		args = append(args, "--include", shellQuote(f))
	}
	for _, f := range append(slices.Clone(acc.ExcludedFolders), suggest...) {
		args = append(args, "--exclude", shellQuote(f))
	}
	return fmt.Sprintf("\nhint: %s marked as junk/trash by the server and will be archived.\n"+
		"      To skip them: %s\n", strings.Join(suggest, ", "), strings.Join(args, " "))
}

// commandName is how the user invokes this tool, for copy-paste hints.
// The wrapper sets ARCHIVUM_COMMAND to its name, wrapperName (./ka and
// ./ma, its old names, run it).
func commandName() string {
	if c := config.Getenv(config.EnvCommand); c != "" {
		return c
	}
	return "archivum"
}

// viaWrapper reports whether the command runs through the Compose wrapper,
// whose hints name Docker Compose commands.
func viaWrapper() bool {
	return isWrapper(commandName())
}

// wrapperName is the Compose wrapper in the directory of an installation
// (#164). Its old names, which wrappers before 1.11 set, still count as the
// wrapper until 2.0: ./ka (1.7 to 1.10) and ./ma (until 1.6).
const wrapperName = "./archivum"

// isWrapper reports whether command is the Compose wrapper: wrapperName or
// one of its old names.
func isWrapper(command string) bool {
	return command == wrapperName || command == "./ka" || command == "./ma"
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// imapLimits is the configuration of an IMAP connection with the
// configured limits and allowed networks; Credentials.Dial adds the server and credentials.
func imapLimits(cfg *config.Config) imapsync.Config {
	return imapsync.Config{MaxFolders: cfg.IMAP.MaxFolders, IdleTimeout: cfg.IMAP.IdleTimeout, AllowedNetworks: cfg.IMAPAllowedNetworks}
}

// newCredentials signs the accounts of a in: with their passwords, and
// OAuth accounts with the configured apps (pklnx/archivum#3).
func newCredentials(a *app, sealer *crypto.Sealer, log *slog.Logger) *archive.Credentials {
	return archive.NewCredentials(a.store, sealer, log, oauthClientsOf(a.cfg)...)
}

// oauthClientsOf returns the OAuth apps; tests point it at fake
// providers (no test-only environment variables).
var oauthClientsOf = oauthClients

// oauthClients are the configured OAuth apps; the redirect URI is the
// public URL plus oauth.CallbackPath.
func oauthClients(cfg *config.Config) []*oauth.Client {
	var out []*oauth.Client
	for _, app := range cfg.OAuth.Apps() {
		out = append(out, oauth.NewClient(app.Provider, app.ClientID, app.ClientSecret, cfg.PublicURL))
	}
	return out
}

func readPassword(fromStdin bool, prompt string) (string, error) {
	if fromStdin || !term.IsTerminal(int(os.Stdin.Fd())) { //nolint:gosec // fd fits in int
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("read password from stdin: %w", err)
		}
		pw := strings.TrimRight(line, "\r\n")
		if pw == "" {
			return "", errors.New("empty password")
		}
		return pw, nil
	}
	fmt.Fprint(os.Stderr, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd())) //nolint:gosec // fd fits in int
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if len(b) == 0 {
		return "", errors.New("empty password")
	}
	return string(b), nil
}

func newAccountListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured accounts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			accounts, err := a.store.ListAccounts(cmd.Context())
			if err != nil {
				return err
			}
			u, err := flagUser(cmd, a)
			if err != nil {
				return err
			}
			names, err := userNames(cmd, a)
			if err != nil {
				return err
			}
			groups, err := userGroupNames(cmd, a)
			if err != nil {
				return err
			}
			addresses, err := a.store.SMTPAddresses(cmd.Context())
			if err != nil {
				return err
			}
			purge, err := a.store.OpenAccountPurge(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tOWNER\tGROUP\tSERVER\tLOGIN\tSTATE\tINCLUDE\tEXCLUDE\tENCRYPTION")
			for _, acc := range accounts {
				if u != nil && (acc.OwnerID == nil || *acc.OwnerID != u.ID) {
					continue
				}
				state := "enabled"
				switch {
				case acc.RemovedAt != nil && purge != nil && purge.AccountID == acc.ID:
					state = "removed (being deleted)"
				case acc.RemovedAt != nil:
					state = "removed"
				case acc.Kind == store.KindImport:
					state = "import"
				case !acc.Enabled:
					state = "disabled"
				}
				switch acc.Kind {
				case store.KindImport:
					fmt.Fprintf(w, "%s\t%s\t%s\timport\t-\t%s\t-\t-\t%s\n", acc.Name, ownerName(names, acc.OwnerID), ownerGroup(groups, acc.OwnerID), state,
						acc.ContentEncryption)
					continue
				case store.KindSMTP:
					// LOGIN lists the addresses it receives for.
					fmt.Fprintf(w, "%s\t%s\t%s\tsmtp\t%s\t%s\t-\t-\t%s\n", acc.Name, ownerName(names, acc.OwnerID), ownerGroup(groups, acc.OwnerID),
						listOrDash(addresses[acc.ID], "-"), state, acc.ContentEncryption)
					continue
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s:%d (%s)\t%s\t%s\t%s\t%s\t%s\n", acc.Name, ownerName(names, acc.OwnerID), ownerGroup(groups, acc.OwnerID), acc.Host, acc.Port, acc.TLSMode,
					acc.Username, state, listOrDash(acc.IncludedFolders, "all"), listOrDash(acc.ExcludedFolders, "-"), acc.ContentEncryption)
			}
			return w.Flush()
		},
	}
}

func listOrDash(l []string, empty string) string {
	if len(l) == 0 {
		return empty
	}
	return strings.Join(l, ", ")
}

// updateAccount saves a change to an account loaded with loadAccount, only
// if nobody changed it in between.
func updateAccount(cmd *cobra.Command, a *app, acc *store.Account, change store.AccountChange) error {
	e := cliAccountTarget(cliTargeted("account.change"), acc)
	e.Detail("fields", accountChangeFields(change))
	if change.Name != nil {
		e.Detail("name", map[string]any{"from": acc.Name, "to": *change.Name})
	}
	if change.Enabled != nil {
		e.Detail("enabled", *change.Enabled)
	}
	if change.SyncInterval != nil {
		e.Detail("sync_interval", archive.FormatOwnInterval(change.SyncInterval.D))
	}
	return staleError(a.store.UpdateAccount(withCLIAudit(cmd, e), acc.Ref(), change))
}

func staleError(err error) error {
	if errors.Is(err, store.ErrStale) {
		return errors.New("the account was changed meanwhile (web UI or another command); run the command again")
	}
	return err
}

func loadAccount(cmd *cobra.Command, name string) (*app, *store.Account, error) {
	a, err := openApp(cmd.Context())
	if err != nil {
		return nil, nil, err
	}
	acc, err := findAccount(cmd, a, name)
	if err != nil {
		a.close()
		return nil, nil, err
	}
	if acc.RemovedAt != nil {
		a.close()
		return nil, nil, fmt.Errorf("account %q was removed; its archived mail is kept, but it cannot be changed or synced", name)
	}
	return a, acc, nil
}

// loadIMAPAccount is loadAccount for commands that only make sense for
// accounts synced from a server.
func loadIMAPAccount(cmd *cobra.Command, name string) (*app, *store.Account, error) {
	a, acc, err := loadAccount(cmd, name)
	if err != nil {
		return nil, nil, err
	}
	switch acc.Kind {
	case store.KindImport:
		a.close()
		return nil, nil, fmt.Errorf("%q is an import account: it has no server and is never synced; run import again to add mail", acc.Name)
	case store.KindSMTP:
		a.close()
		return nil, nil, fmt.Errorf("%q is an smtp account: it has no server and is never synced; it receives mail from a mail server", acc.Name)
	}
	return a, acc, nil
}

// loadEnableableAccount is loadAccount for enable and disable: IMAP
// accounts are synced only when enabled, smtp accounts receive only when
// enabled. Import accounts are never enabled.
func loadEnableableAccount(cmd *cobra.Command, name string) (*app, *store.Account, error) {
	a, acc, err := loadAccount(cmd, name)
	if err != nil {
		return nil, nil, err
	}
	if acc.Kind == store.KindImport {
		a.close()
		return nil, nil, fmt.Errorf("%q is an import account: it is never synced, so it cannot be enabled or disabled", acc.Name)
	}
	return a, acc, nil
}

func newAccountFoldersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "folders NAME",
		Short: "Connect to the server and show which folders would be archived",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadIMAPAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			sealer, err := a.cfg.Sealer()
			if err != nil {
				return err
			}
			// The stored password, or an OAuth account's access token.
			creds := newCredentials(a, sealer, newLogger(a.cfg.LogLevel))
			conn, err := creds.Dial(cmd.Context(), acc, imapLimits(a.cfg), nil)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			folders, err := conn.ListFolders()
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ARCHIVE\tFOLDER\tROLE\tATTRIBUTES")
			for _, f := range folders {
				mark := "no"
				if archive.FolderSelected(f.Name, acc.IncludedFolders, acc.ExcludedFolders) {
					mark = "yes"
				}
				role := f.SpecialUse()
				if role == "" {
					role = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", mark, f.Name, role, strings.Join(f.Attrs, " "))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			printExclusionHint(acc, folders)
			return nil
		},
	}
}

func newAccountSetFoldersCmd() *cobra.Command {
	var included, excluded []string
	cmd := &cobra.Command{
		Use:   "set-folders NAME",
		Short: "Replace the include/exclude folder lists (no flags = archive all folders)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadIMAPAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			change := store.AccountChange{Folders: &store.FolderFilters{Included: included, Excluded: excluded}}
			if err := updateAccount(cmd, a, acc, change); err != nil {
				return err
			}
			fmt.Printf("folder filters of %q updated\n", acc.Name)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&included, "include", nil, "only archive these folders (repeatable)")
	cmd.Flags().StringArrayVar(&excluded, "exclude", nil, "skip these folders (repeatable)")
	return cmd
}

func newAccountSetPasswordCmd() *cobra.Command {
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "set-password NAME",
		Short: "Replace the stored IMAP password",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadIMAPAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			sealer, err := a.cfg.Sealer()
			if err != nil {
				return err
			}
			pw, err := readPassword(passwordStdin, "new IMAP password for "+acc.Username+": ")
			if err != nil {
				return err
			}
			enc, err := archive.SealPassword(sealer, acc.ID, pw)
			if err != nil {
				return err
			}
			if err := updateAccount(cmd, a, acc, store.AccountChange{PasswordEnc: enc}); err != nil {
				return err
			}
			fmt.Printf("password of %q updated\n", acc.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "read the password from stdin")
	return cmd
}

func newAccountRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename NAME NEW-NAME",
		Short: "Rename an account (its archived mail moves with it)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := archive.ValidateAccountName(args[1]); err != nil {
				return err
			}
			// Loaded first for its checks (exists, not removed, --user).
			a, _, err := loadAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			// A password still bound to the old name would no longer decrypt
			// after renaming: bind all passwords to the account ID first.
			sealer, err := a.cfg.Sealer()
			if err != nil {
				return err
			}
			if _, err := archive.UpgradePasswords(cmd.Context(), a.store, sealer); err != nil {
				return err
			}
			acc, err := findAccount(cmd, a, args[0]) // after the upgrade: new version
			if err != nil {
				return err
			}
			if err := updateAccount(cmd, a, acc, store.AccountChange{Name: &args[1]}); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("an account named %q already exists (removed accounts keep their name)", args[1])
				}
				return err
			}
			fmt.Printf("account %q renamed to %q\n", args[0], args[1])
			return nil
		},
	}
}

func newAccountEnableCmd(enable bool) *cobra.Command {
	use, short := "disable NAME", "Exclude an account from sync, or stop an smtp account receiving (archived data is kept)"
	if enable {
		use, short = "enable NAME", "Include an account in sync, or let an smtp account receive"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadEnableableAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			return updateAccount(cmd, a, acc, store.AccountChange{Enabled: &enable})
		},
	}
}

func newAccountRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove NAME",
		Short: "Remove an account (archived mail is kept)",
		Long: `Remove an account. If mail from it is already archived, the mail stays
searchable and keeps showing where it came from; the account's password is
deleted and it is never synced again. An account without archived mail is
deleted completely; a removed account with archived mail can be deleted
completely afterwards with "account purge NAME".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			// Not while a sync writes folders and messages for the account.
			res, grant, ok, err := a.store.RemoveAccountLockedGrant(withCLIAudit(cmd, cliAccountTarget(cliTargeted("account.remove"), acc)), acc.Ref())
			if err != nil {
				return staleError(err)
			}
			if !ok {
				return archive.ErrSyncRunning
			}
			// An OAuth account's grant ends at the provider too (Google),
			// best effort: the removal stands.
			if grant != nil {
				revokeRemoved(cmd.Context(), a, grant)
			}
			if res == store.AccountDeleted {
				fmt.Printf("account %q deleted\n", acc.Name)
			} else {
				fmt.Printf("account %q removed; its archived mail is kept\n", acc.Name)
				fmt.Printf("delete it completely with: account purge %s%s\n", shellQuote(acc.Name), userArg(cmd))
			}
			return nil
		},
	}
}

func newSyncCmd() *cobra.Command {
	var (
		only      []string
		reconcile bool
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Copy new messages from all enabled accounts",
		Long: `Copy new messages from all enabled accounts into the archive.

The server is never modified: folders are opened read-only and messages are
fetched without setting the \Seen flag. Messages deleted on the server stay in
the archive. Run this periodically (cron, systemd timer).

After a folder's sync, it is reconciled when due: the server lists every UID
and its flags (no message bodies), and messages it no longer lists are marked
as gone, while flags are updated. A folder is due once a day
(` + config.EnvReconcileInterval + `, "0" for only with --reconcile).
--reconcile compares every selected folder now.

With ` + config.EnvNotifyWebhookURL + ` set, alerts for accounts whose syncs keep
failing, and their recovery, are sent at the end.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			sealer, err := a.cfg.Sealer()
			if err != nil {
				return err
			}
			blobs, ar, err := openArchiveBlobs(cmd.Context(), a, "sync", archive.RoleWriter)
			if err != nil {
				return err
			}
			defer ar.Close()
			log := newLogger(a.cfg.LogLevel)
			// The command line runs without a time limit: it is interactive.
			syncer := &archive.Syncer{
				Store: a.store, Blobs: blobs, Sealer: sealer, Logger: log, Credentials: newCredentials(a, sealer, log),
				ReconcileInterval:    a.cfg.ReconcileInterval,
				MaxReconcileMessages: a.cfg.IMAP.ReconcileMaxMessages, IMAP: imapSettings(a.cfg),
				Storage: newStorageGate(a, log),
			}
			var owner *int64
			if u, err := flagUser(cmd, a); err != nil {
				return err
			} else if u != nil {
				owner = &u.ID
			}
			names, err := userNames(cmd, a)
			if err != nil {
				return err
			}
			if err := refuseImportAccounts(cmd, a, only, owner); err != nil {
				return err
			}
			results, err := syncer.SyncAll(cmd.Context(), only, owner, archive.SyncOptions{Reconcile: reconcile})
			// A last read writes the transitions this run caused (without
			// serve), so that the alerts below and ./archivum usage show them.
			finalStorageRead(cmd.Context(), syncer.Storage)
			deliverAfterSync(cmd.Context(), a, newNotifier(a, log), log)
			failed, paused := 0, 0
			for _, r := range results {
				status := "ok"
				switch {
				case errors.Is(r.Err, archive.ErrSyncRunning):
					status = "skipped: already syncing (web server or another run)"
				case r.IsPaused():
					status = "paused: " + pausedMessage(cmd.Context(), a, r.Err) + "; run the same command again once space is freed"
					paused++
				case r.Err != nil:
					status = "error: " + r.Err.Error()
					failed++
				}
				label := r.Account
				if len(names) > 1 {
					label = ownerName(names, r.OwnerID) + "/" + r.Account
				}
				var rec string
				if rc := r.Reconcile; rc.Folders > 0 {
					rec = fmt.Sprintf("gone=%-4d back=%-4d flags=%-4d ", rc.Gone, rc.Back, rc.FlagsChanged)
				}
				if r.Skipped > 0 {
					// Deleted by retention and expired here: not archived again.
					rec += fmt.Sprintf("deleted=%d ", r.Skipped)
				}
				fmt.Printf("%-20s fetched=%-6d new=%-6d %s%s\n", label, r.Fetched, r.New, rec, status)
			}
			if err != nil {
				return err
			}
			if len(only) > 0 && len(results) == 0 {
				return fmt.Errorf("no account matches %v", only)
			}
			if failed > 0 {
				return &exitError{msg: fmt.Sprintf("%d account(s) failed", failed)}
			}
			if paused > 0 {
				return &exitError{msg: fmt.Sprintf("%d account(s) paused: storage limit reached", paused), code: exitPaused}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&only, "account", nil, "only sync these accounts (repeatable; also syncs disabled ones)")
	cmd.Flags().String("user", "", "only sync this user's accounts")
	cmd.Flags().BoolVar(&reconcile, "reconcile", false, "compare every selected folder with the server now, not only due ones")
	return cmd
}

// refuseImportAccounts fails if a name given to sync --account is an import
// or smtp account (of the owner, if set).
func refuseImportAccounts(cmd *cobra.Command, a *app, only []string, owner *int64) error {
	if len(only) == 0 {
		return nil
	}
	accounts, err := a.store.ListAccounts(cmd.Context())
	if err != nil {
		return err
	}
	for _, acc := range accounts {
		if acc.Kind.HasServer() || acc.RemovedAt != nil || owner != nil && (acc.OwnerID == nil || *acc.OwnerID != *owner) {
			continue
		}
		for _, name := range only {
			if !strings.EqualFold(name, acc.Name) {
				continue
			}
			if acc.Kind == store.KindSMTP {
				return fmt.Errorf("%s is an smtp account; it receives mail from a mail server and is never synced", acc.Name)
			}
			return fmt.Errorf("%s is an import account; run import again instead", acc.Name)
		}
	}
	return nil
}

func newServeCmd() *cobra.Command {
	var listen string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the web server (UI, JSON API, sync schedule)",
		Long: `Run the web server: the UI, the JSON API and the sync schedule
(` + config.EnvSyncInterval + `, default 6h).

Everything except the login page needs a login; create users with
"user add". Requests are only accepted with a Host header listed in
` + config.EnvAllowedHosts + ` (default: localhost, 127.0.0.1, ::1), which blocks DNS
rebinding; state-changing requests must come from the same origin. Use HTTPS
(a reverse proxy or tailscale serve) when the server is reachable from a
network.

With ` + config.EnvSMTPListen + ` set, it also receives mail for smtp accounts
(journaling from a mail server): from mail servers that log in over STARTTLS
(` + config.EnvSMTPAuth + `=required, the default), or with
` + config.EnvSMTPAuth + `=off from the networks in
` + config.EnvSMTPAllowedNetworks + `.

It needs the secret key (` + config.EnvSecretKeyFile + ` or ` + config.EnvSecretKey + `)
and refuses to start without it (exit code 4).

It listens at once; until it is ready, /healthz answers 503 with
{"status":"starting"} and every other request 503. At start it takes the
migration lock, waiting while a migrate or another start holds it. With
` + config.EnvMigrateOnStart + `=on it then applies pending migrations as migrate does;
it refuses to start (exit code 4) while migrations are pending or a newer
version migrated the database. A migration that fails ends it with exit
code 3. It then checks the secret key against the instance and refuses
another one (exit code 4; see secret-key accept). See
docs/guide/operations.md, "Upgrades".

On a new instance (no user, no message yet) it first turns encryption at
rest on with the archive key, and refuses to start without one (exit code
4), unless ` + config.EnvEncryptionAtSetup + `=off (test instances only).
With a setup token (` + config.EnvSetupTokenFile + ` or ` + config.EnvSetupToken + `; see
setup token), the link ` + config.EnvPublicURL + `/#setup=<token> creates the first
admin once.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			log := newLogger(cfg.LogLevel)
			// Before it listens or migrates (#396, step 0).
			if cfg.SecretKey == nil {
				return missingSecretKeyError()
			}
			if cfg.SetupToken, err = config.SetupTokenFromEnv(cfg); err != nil {
				return err
			}
			ln, err := (&net.ListenConfig{}).Listen(cmd.Context(), "tcp", listen)
			if err != nil {
				return err
			}
			return runServe(cmd.Context(), cfg, log, ln)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:8080", "address to listen on")
	return cmd
}

func newReindexCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reindex",
		Short: "Extract search data from messages archived by an older version, and attachment text",
		Long: `Extract the body text, the To and Cc recipients and the attachment names of
messages archived by an older version, so search and its filters find them.
Then extract the text of PDF, Office and text attachments of all messages that
have none yet (after an upgrade to 1.13.0, the Office files of older
messages), in the foreground, until none is left (the web server, or the
worker service, does the same in the background; installations that run
only sync or import from cron get attachment text only from this command).
` + config.EnvJobWorkers + ` (default 1; 0 counts as 1) sets how many messages run at
a time; PDFs are read one at a time. Messages that another process is extracting, or that
wait for a retry, are left to it; the command says how many. Needed once
after an upgrade that says so; sync and import index new messages
themselves. Safe to interrupt and rerun, and to run while the web server,
the worker and syncs run.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			blobs, ar, err := openArchiveBlobs(cmd.Context(), a, "reindex", archive.RoleWriter)
			if err != nil {
				return err
			}
			defer ar.Close()
			log := newLogger(a.cfg.LogLevel)
			n, err := archive.Reindex(cmd.Context(), a.store, blobs, log)
			if errors.Is(err, archive.ErrReindexRunning) {
				return err
			}
			if err != nil {
				fmt.Printf("updated %d message(s)\n", n)
				return err
			}
			extracted, left, err := reindexAttachments(cmd.Context(), a, blobs, log)
			fmt.Printf("updated %d message(s), extracted text of %d attachment(s)\n", n, extracted)
			if err != nil {
				return err
			}
			if left > 0 {
				fmt.Printf("%d attachment job(s) are held by another process or wait for a retry; they finish there\n", left)
			}
			return nil
		},
	}
}

// reindexAttachments enqueues the attachment backfill, runs the repair of
// the attachment text flags once (as serve and worker do at start and
// every 15 minutes: installations that run only sync or import from cron
// catch up here), and works off the attachment kinds in the foreground
// until none is due. It returns how many attachments with text it stored
// and how many of the kinds' jobs are left to other processes or to a
// retry.
func reindexAttachments(ctx context.Context, a *app, blobs *blobstore.Store, log *slog.Logger) (int64, int64, error) {
	if _, err := a.store.EnqueueJobs(ctx, []store.NewJob{store.AttachmentBackfillJob()}, false); err != nil {
		return 0, 0, err
	}
	(&attachmentRepair{store: a.store, log: log}).pass(ctx)
	x := attachmentIndexer(a, blobs, log)
	defer func() { _ = processExtractor(log).Close() }()
	kinds := &jobs.Registry{}
	if err := x.Register(kinds); err != nil {
		return 0, 0, err
	}
	pool := &jobs.Pool{Store: a.store, Kinds: kinds, Workers: max(a.cfg.JobWorkers, 1), Logger: log, UntilIdle: true}
	if err := pool.Run(ctx); err != nil {
		return x.Extracted(), 0, err
	}
	if err := ctx.Err(); err != nil {
		return x.Extracted(), 0, err
	}
	stats, err := a.store.JobStats(ctx)
	if err != nil {
		return x.Extracted(), 0, err
	}
	var left int64
	for _, s := range stats {
		if s.Kind == store.JobAttachmentText || s.Kind == store.JobAttachmentBackfill {
			left += s.Queued + s.Retrying + s.Running
		}
	}
	return x.Extracted(), left, nil
}

func newStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show archive statistics and the last sync per account",
		Long: `Show per account its ID (as listed by /healthz/sync and in alerts), its
SOURCE, the number of folders and messages, in GONE how many of its messages
are no longer on the server (found by reconcile; "-" for import and smtp
accounts), the last sync, and in FAILED how many syncs in a row failed and
since when.

SOURCE tells what the account guarantees: "snapshot (IMAP)" archives what is
in the mailbox at each sync, so mail deleted between two syncs is missed;
"complete (SMTP)" receives a copy of every message from the mail server; for
it, LAST SYNC is when it last received a message. "import" holds mail
imported from files.

For IMAP accounts, EVERY is how often the web server's schedule syncs it:
"(default)" for ARCHIVUM_SYNC_INTERVAL, "(min)" when the account's own
interval is below ARCHIVUM_SYNC_INTERVAL_MIN, "manual" when it is not on
the schedule, "off" when the schedule is off. NEXT SYNC is when the
schedule syncs it next ("due" when that has passed). HEALTH is "ok",
"failing" or "stale", as in /healthz/sync; this command cannot see the web
server's queue, so an account waiting there may show "stale" here while the
web UI shows it as queued.

Without --user, a line shows the storage of the instance: stored messages
(a message stored in several message stores counts once in each) and their
bytes ("usage" shows them per group and account), the progress of the
storage split and of each open separation (see "storage split" and "user
separate"), and the customer groups that wait for their deduplication
choice ("group set-deduplicate").

A line counts the background jobs per kind (such as attachment text):
queued (with how long the oldest has been due), retrying, running and
failed; "jobs retry KIND" queues failed ones again. The last line shows
encryption at rest: on, off, or an unfinished "encryption enable" or
"disable" with its progress and the command that finishes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openAppSchemaWarn(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			var owner *int64
			if u, err := flagUser(cmd, a); err != nil {
				return err
			} else if u != nil {
				owner = &u.ID
			}
			names, err := userNames(cmd, a)
			if err != nil {
				return err
			}
			stats, unique, err := a.store.Stats(cmd.Context(), owner)
			if err != nil {
				return err
			}
			health, err := a.store.SyncHealth(cmd.Context(), owner)
			if err != nil {
				return err
			}
			received, err := a.store.LastReceived(cmd.Context())
			if err != nil {
				return err
			}
			running, err := a.store.SyncingAccounts(cmd.Context())
			if err != nil {
				return err
			}
			runs, err := a.store.LastRuns(cmd.Context())
			if err != nil {
				return err
			}
			sched, now := scheduleOf(a.cfg), time.Now()
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tACCOUNT\tSOURCE\tOWNER\tENABLED\tFOLDERS\tMESSAGES\tGONE\tLAST SYNC\tEVERY\tNEXT SYNC\tHEALTH\tSTATUS\tFAILED")
			for _, s := range stats {
				last, status := "never", "-"
				if s.LastRunAt != nil {
					last = s.LastRunAt.Local().Format(time.DateTime)
				}
				if s.LastStatus != nil {
					status = *s.LastStatus
				}
				enabled, gone := fmt.Sprint(s.Enabled), fmt.Sprint(s.Gone)
				switch s.Kind {
				case store.KindImport:
					enabled, gone = "import", "-"
				case store.KindSMTP:
					gone, last, status = "-", "never", "-"
					if t, ok := received[s.AccountID]; ok {
						last, status = t.Local().Format(time.DateTime), "received"
					}
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.AccountID, s.Account, sourceLabel(s.Kind),
					ownerName(names, s.OwnerID), enabled, s.Folders, s.Messages, gone, last,
					everyColumn(sched, s), nextColumn(sched, s, now), healthColumn(a.cfg, sched, s, health[s.AccountID], running, runs, now),
					status, failedColumn(health[s.AccountID]))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if owner != nil {
				fmt.Printf("\nunique messages of this user: %d\n", unique)
			} else {
				fmt.Printf("\nunique messages in archive: %d\n", unique)
				line, err := storageStatus(cmd.Context(), a)
				if err != nil {
					return err
				}
				fmt.Println(line)
				lines, err := storeStatusLines(cmd.Context(), a)
				if err != nil {
					return err
				}
				content, err := contentStatusLines(cmd.Context(), a)
				if err != nil {
					return err
				}
				for _, l := range append(lines, content...) {
					fmt.Println(l)
				}
			}
			line, err := attestStatus(cmd.Context(), a, time.Now())
			if err != nil {
				return err
			}
			fmt.Println(line)
			if line, err = retentionStatus(cmd, a); err != nil {
				return err
			}
			fmt.Println(line)
			if line, err = jobsStatus(cmd.Context(), a); err != nil {
				return err
			}
			fmt.Println(line)
			if line, err = atRestStatus(cmd.Context(), a); err != nil {
				return err
			}
			fmt.Println(line)
			if line, err = schemaStatus(cmd.Context(), a.store); err != nil {
				return err
			}
			fmt.Println(line)
			is, err := a.store.InstanceStatus(cmd.Context(), version)
			if err != nil {
				return err
			}
			is.EncryptionAtSetupOff = !a.cfg.EncryptionAtSetup
			if line = setupStatus(is); line != "" {
				fmt.Println(line)
			}
			return nil
		},
	}
	cmd.Flags().String("user", "", "only this user's accounts")
	return cmd
}

// sourceLabel names where an account's mail comes from and what that
// guarantees.
func sourceLabel(k store.AccountKind) string {
	switch k {
	case store.KindSMTP:
		return "complete (SMTP)"
	case store.KindImport:
		return "import"
	default:
		return "snapshot (IMAP)"
	}
}

// revokeRemoved revokes the grant of a removed OAuth account at its
// provider; a failure is printed, the removal stands. A grant another
// account of the archive still uses is kept (pklnx/archivum#81).
func revokeRemoved(ctx context.Context, a *app, grant *store.OAuthGrant) {
	if grant.InUse {
		name := archive.ProviderName(grant.Provider)
		fmt.Fprintf(os.Stderr, "note: the sign-in with %s stays: another account of this archive signs in to the same %s account\n", name, name)
		return
	}
	log := newLogger(a.cfg.LogLevel)
	sealer, err := a.cfg.Sealer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: the sign-in was not revoked at the provider: %v\n", err)
		return
	}
	if err := newCredentials(a, sealer, log).RevokeRemoved(ctx, grant); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; the account is removed\n", err)
		return
	}
	if p, ok := oauthProvider(a.cfg, grant.Provider); ok && p.RevokeURL == "" {
		fmt.Fprintf(os.Stderr, "note: %s has no way to revoke the sign-in from here; remove the app's access on the account page of the mailbox\n", p.Name)
	}
}

// oauthProvider returns the configured provider with ID id.
func oauthProvider(cfg *config.Config, id string) (oauth.Provider, bool) {
	for _, app := range cfg.OAuth.Apps() {
		if app.Provider.ID == id {
			return app.Provider, true
		}
	}
	return oauth.Provider{}, false
}

// imapSettings are the operator's IMAP limits and allowed networks for
// syncs, fills and login checks.
func imapSettings(cfg *config.Config) archive.IMAPSettings {
	return archive.IMAPSettings{MaxFolders: cfg.IMAP.MaxFolders, IdleTimeout: cfg.IMAP.IdleTimeout, AllowedNetworks: cfg.IMAPAllowedNetworks}
}
