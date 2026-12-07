package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/quota"
	"github.com/keepia/archive/internal/smtpd"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/web"
)

// startSMTP starts the SMTP server for smtp accounts. The returned stop
// shuts it down and waits until messages being stored are committed; it
// must run before the store closes. deferrals counts the recipients it
// deferred for storage, for /api/metrics.
func startSMTP(ctx context.Context, a *app, blobs *blobstore.Store, storage *quota.Gate, log *slog.Logger) (stop func(), deferrals func() uint64, err error) {
	c := a.cfg.SMTP
	srv := &smtpd.Server{
		Store: a.store, Blobs: blobs, Logger: log, Allowed: c.AllowedNetworks, Storage: storage,
		Hostname: c.Hostname, MaxSize: c.MaxSize, Auth: c.Auth, MaxConnsPerAddr: c.MaxConnsPerAddr,
	}
	var certs *smtpd.CertReloader
	if c.TLSCert != "" {
		// Reloaded within a minute of a change: renewals need no restart.
		certs, err = smtpd.NewCertReloader(c.TLSCert, c.TLSKey, log)
		if err != nil {
			return nil, nil, fmt.Errorf("%s/%s: %w", config.EnvSMTPTLSCert, config.EnvSMTPTLSKey, err)
		}
		srv.TLS = &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12}
	}
	if c.Auth {
		// Its own limiter: failed SMTP logins never block the web login.
		srv.Limiter = auth.NewLimiter()
	}
	if c.Microsoft {
		srv.MicrosoftNetworks = microsoftNetworks(c)
	}
	l, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", config.EnvSMTPListen, err)
	}
	nets := make([]string, 0, len(c.AllowedNetworks))
	for _, p := range c.AllowedNetworks {
		nets = append(nets, p.String())
	}
	mode := config.SMTPAuthOff
	if c.Auth {
		mode = config.SMTPAuthRequired
	}
	attrs := []any{"addr", l.Addr().String(), "auth", mode, "allowed_networks", nets, "max_size", c.MaxSize,
		"starttls", srv.TLS != nil}
	if certs != nil {
		attrs = append(attrs, "cert_not_after", certs.NotAfter())
	}
	if c.Auth {
		attrs = append(attrs, "max_conns_per_addr", c.MaxConnsPerAddr, "microsoft_networks", len(srv.MicrosoftNetworks))
	}
	// Postfix drops a journal copy the archive refuses as too large, so its
	// message_size_limit must not be larger.
	log.Info("smtp on", append(attrs, "hint", "Postfix message_size_limit must not exceed max_size")...)
	if c.Microsoft && !c.HostnameSet {
		// Journal addresses carry the host name, and Exchange Online's
		// connector checks it against the certificate.
		log.Warn("smtp hostname not set", "hostname", c.Hostname,
			"hint", fmt.Sprintf("set %s to the name in the certificate: Exchange Online delivers journal reports to it", config.EnvSMTPHostname))
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ctx, l); err != nil {
			log.Error("smtp server stopped", "err", err)
		}
	}()
	return func() {
		cancel()
		<-done
	}, srv.StorageDeferrals, nil
}

func newAccountAddSMTPCmd() *cobra.Command {
	var addresses []string
	cmd := &cobra.Command{
		Use:   "add-smtp NAME --address ADDRESS",
		Short: "Add an smtp account that receives copies of every message from a mail server",
		Long: `Add an smtp account. It receives every message a mail server sends to one of
its addresses over SMTP (journaling, for example Postfix always_bcc or
recipient_bcc_maps), so unlike an IMAP account it misses nothing that is
deleted between two syncs. The web server receives the mail when
` + config.EnvSMTPListen + ` is set.

An address carries no "+extension": the mail server may encode the original
recipient there (archive+alice=example.com@archive.local), and the archive
stores alice@example.com as the recipient.`,
		Example: `  keepia-archive account add-smtp journal --address archive@archive.local`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			acc := store.Account{Name: args[0], Enabled: true}
			if acc.OwnerID, err = newOwner(cmd, a); err != nil {
				return err
			}
			e := cliTargeted("account.add")
			e.SetTarget(store.TargetAccount, "", acc.Name) // the ID is set when it exists
			e.Detail("kind", string(store.KindSMTP))
			e.Detail("addresses", addresses)
			if err := a.store.CreateSMTPAccount(withCLIAudit(cmd, e), &acc, addresses); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("an account named %q already exists for this user (removed accounts keep their name)", acc.Name)
				}
				return err
			}
			fmt.Printf("smtp account %q added for %s\n", acc.Name, strings.Join(addresses, ", "))
			if a.cfg.SMTP == nil {
				fmt.Printf("\nhint: set %s, and %s and %s (or %s=%s with %s), for the web server to receive mail.\n",
					config.EnvSMTPListen, config.EnvSMTPTLSCert, config.EnvSMTPTLSKey,
					config.EnvSMTPAuth, config.SMTPAuthOff, config.EnvSMTPAllowedNetworks)
			}
			fmt.Printf("hint: create the mail server's SMTP login (user name %s) with: %s account smtp-secret %s%s --new\n",
				auth.SMTPUsername(acc.ID), commandName(), shellQuote(acc.Name), userArg(cmd))
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&addresses, "address", nil, "address the account receives for (repeatable; required)")
	_ = cmd.MarkFlagRequired("address")
	return cmd
}

func newAccountSMTPAddressesCmd() *cobra.Command {
	var add, remove []string
	cmd := &cobra.Command{
		Use:   "smtp-addresses NAME [--add ADDRESS] [--remove ADDRESS]",
		Short: "Show or change the addresses of an smtp account",
		Long: `Show the addresses an smtp account receives for, or add and remove some.
An address belongs to one account; the account keeps at least one. Mail to
an address no account receives for is refused with 550, and the mail
server drops it without telling anyone.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, acc, err := loadAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			if acc.Kind != store.KindSMTP {
				return fmt.Errorf("%q is not an smtp account", acc.Name)
			}
			if len(add)+len(remove) > 0 {
				e := cliAccountTarget(cliTargeted("account.change"), acc)
				e.Detail("fields", []string{"addresses"})
				e.Detail("added", add)
				e.Detail("removed", remove)
				if err := a.store.ChangeSMTPAddresses(withCLIAudit(cmd, e), acc.Ref(), add, remove); err != nil {
					return staleError(err)
				}
			}
			all, err := a.store.SMTPAddresses(cmd.Context())
			if err != nil {
				return err
			}
			for _, addr := range all[acc.ID] {
				fmt.Println(addr)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&add, "add", nil, "address to add (repeatable)")
	cmd.Flags().StringArrayVar(&remove, "remove", nil, "address to remove (repeatable)")
	return cmd
}

var graceDays = regexp.MustCompile(`^([0-9]{1,2})d$`)

// parseGrace parses --grace: whole days such as "7d", 0 to 30.
func parseGrace(v string) (time.Duration, error) {
	m := graceDays.FindStringSubmatch(v)
	if v == "0" {
		m = []string{v, v}
	}
	if m == nil {
		return 0, fmt.Errorf("--grace %q: give whole days, for example 7d", v)
	}
	n, _ := strconv.Atoi(m[1])
	d := time.Duration(n) * 24 * time.Hour
	if d > store.MaxSMTPGrace {
		return 0, fmt.Errorf("--grace %q: at most 30d", v)
	}
	return d, nil
}

// credentialWord names a kind of SMTP credential in the command's output.
func credentialWord(k store.SMTPCredentialKind) string {
	if k == store.SMTPKindJournal {
		return "journal address"
	}
	return "secret"
}

// credentialShown is how the command shows a credential: its prefix and
// last characters.
func credentialShown(c *store.SMTPCredential) string {
	prefix := auth.SMTPSecretPrefix
	if c.Kind == store.SMTPKindJournal {
		prefix = auth.JournalLocalPartPrefix
	}
	return prefix + "…" + c.Hint
}

// microsoftNetworks returns the ranges of the journal path: the built-in
// ones for "builtin".
func microsoftNetworks(c *config.SMTP) []netip.Prefix {
	if c.MicrosoftNetworks != nil {
		return c.MicrosoftNetworks
	}
	return smtpd.BuiltinMicrosoftNetworks()
}

// journalAddressHint tells, after a journal address was created, why it
// does not receive yet: the SMTP server is off, runs without logins, or
// does not take Exchange Online's journal reports; "" when it receives.
func journalAddressHint(c *config.SMTP) string {
	switch {
	case c == nil:
		return fmt.Sprintf("the SMTP server is off: set %s for the web server to receive mail", config.EnvSMTPListen)
	case !c.Auth:
		return fmt.Sprintf("%s is %s: journal addresses work only with %s, and with %s mail to them is refused",
			config.EnvSMTPAuth, config.SMTPAuthOff, config.SMTPAuthRequired, config.SMTPAuthOff)
	case !c.Microsoft:
		return fmt.Sprintf("Exchange Online cannot deliver to it yet: set %s=%s for the web server to take journal reports without a login",
			config.EnvSMTPMicrosoftNetworks, config.SMTPMicrosoftBuiltin)
	}
	return ""
}

// journalHostnameHint tells, after a journal address was created while the
// SMTP server runs without KEEPIA_ARCHIVE_SMTP_HOSTNAME, which host name
// goes after the @: the address was printed with a placeholder, since the
// machine's own name (a container's name) does not work for Exchange
// Online (keepia/archive#85). "" when the server is off or the name is set.
func journalHostnameHint(c *config.SMTP) string {
	if c == nil || c.HostnameSet {
		return ""
	}
	return fmt.Sprintf("%s is not set: put the name in the SMTP server's certificate after the @ (Exchange Online's connector checks it), and set the variable for the web server too, which shows the address in the web UI",
		config.EnvSMTPHostname)
}

// setWebSMTP hands the SMTP server's settings to the web server. The host
// name goes only when KEEPIA_ARCHIVE_SMTP_HOSTNAME is set: without it the
// config holds the machine's own name, which in a container is the
// container's and no journal address can use (keepia/archive#85), so the
// web UI shows the address without a host name and says so.
func setWebSMTP(opts *web.Options, c *config.SMTP) {
	if c == nil {
		return
	}
	opts.SMTPListen = c.Listen
	opts.SMTPAuth = c.Auth
	if c.HostnameSet {
		opts.SMTPHostname = c.Hostname
	}
	opts.SMTPMicrosoft = c.Microsoft
}

func newAccountSMTPSecretCmd() *cobra.Command {
	var create, journal bool
	var grace string
	var revoke int64
	cmd := &cobra.Command{
		Use:   "smtp-secret NAME [--new [--journal-address] [--grace 7d] | --revoke ID]",
		Short: "List, create or revoke the SMTP secrets and journal addresses of an smtp account",
		Long: `List the SMTP login of an smtp account: its user name, smtp-<account id>,
and its secrets and journal addresses, by kind and last characters, with
their state. Revoked and expired ones stay listed for 30 days.

--new creates a secret and prints it once, with the line for the mail
server's SASL password map; only its hash is stored. The current secret
stays usable for --grace (default 7d, at most 30d) so the mail server can
switch without losing mail; --grace 0 revokes it at once. A secret that was
already expiring is revoked: an account has at most two usable secrets.

--new --journal-address creates a journal address instead and prints it
once: the address Exchange Online delivers the account's journal reports
to, without a login. Its local part is the secret; only its hash is
stored. Journal addresses rotate like secrets, separately from them: at
most two are usable, and --grace applies to the current journal address.
Revoked and expired journal addresses are never usable again; they are
kept, unlisted after 30 days, until the account is purged.

--revoke ID revokes a secret or journal address at once.

The user who owns the account and the admins manage the secrets in the web
UI too. Locking the owner does not stop them: rotate or revoke them when the
owner should no longer know a usable one.`,
		Example: `  keepia-archive account smtp-secret journal
  keepia-archive account smtp-secret journal --new
  keepia-archive account smtp-secret journal --new --grace 0
  keepia-archive account smtp-secret journal --new --journal-address
  keepia-archive account smtp-secret journal --revoke 12`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := cmd.Flags().Changed
			switch {
			case create && changed("revoke"):
				return errors.New("give --new or --revoke, not both")
			case changed("grace") && !create:
				return errors.New("--grace needs --new")
			case journal && !create:
				return errors.New("--journal-address needs --new")
			}
			kind := store.SMTPKindLogin
			if journal {
				kind = store.SMTPKindJournal
			}
			var graceD time.Duration
			if create {
				var err error
				if graceD, err = parseGrace(grace); err != nil {
					return err
				}
			}
			a, acc, err := loadAccount(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			if acc.Kind != store.KindSMTP {
				return fmt.Errorf("%q is not an smtp account; only smtp accounts have SMTP secrets", acc.Name)
			}
			username := auth.SMTPUsername(acc.ID)
			switch {
			case create:
				newSecret := auth.NewSMTPSecret
				if kind == store.SMTPKindJournal {
					newSecret = auth.NewJournalAddressSecret
				}
				secret, hash, hint, err := newSecret()
				if err != nil {
					return err
				}
				days := int(graceD / (24 * time.Hour))
				e := cliAccountTarget(cliTargeted("smtp_credential.create"), acc)
				e.Detail("hint", hint)
				e.Detail("grace_days", days)
				c, previous, err := a.store.CreateSMTPCredential(withCLIAudit(cmd, e), acc.Ref(), store.NewSMTPCredential{
					Kind: kind, Hash: hash, Hint: hint, Grace: graceD, Now: time.Now(),
				})
				if err != nil {
					return staleError(err)
				}
				word := credentialWord(kind)
				for _, p := range previous {
					if p.RevokedAt != nil {
						fmt.Printf("%s %d revoked\n", word, p.ID)
					} else {
						fmt.Printf("%s %d stays usable until %s\n", word, p.ID, p.ExpiresAt.Local().Format(time.DateTime))
					}
				}
				fmt.Printf("%s %d created for %q. It is shown only now:\n\n", word, c.ID, acc.Name)
				if kind == store.SMTPKindJournal {
					domain := "<the SMTP server's host name>"
					if a.cfg.SMTP != nil && a.cfg.SMTP.HostnameSet {
						domain = a.cfg.SMTP.Hostname
					}
					fmt.Printf("journal address: %s@%s\n\n", secret, domain)
					fmt.Println("Keep it secret: Exchange Online delivers the account's journal reports to it without a login.")
					if h := journalAddressHint(a.cfg.SMTP); h != "" {
						fmt.Printf("hint: %s\n", h)
					}
					if h := journalHostnameHint(a.cfg.SMTP); h != "" {
						fmt.Printf("hint: %s\n", h)
					}
					return nil
				}
				fmt.Printf("user name: %s\nsecret:    %s\n\n", username, secret)
				fmt.Println("Postfix SASL password map (use the host and port the mail server connects to):")
				fmt.Printf("[archive.example]:587 %s:%s\n", username, secret)
				return nil
			case changed("revoke"):
				e := cliAccountTarget(cliTargeted("smtp_credential.revoke"), acc)
				c, err := a.store.RevokeSMTPCredential(withCLIAudit(cmd, e), &acc.ID, revoke, nil, time.Now())
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("%q has no secret or journal address %d that is not revoked", acc.Name, revoke)
				}
				if err != nil {
					return err
				}
				fmt.Printf("%s %d (%s) of %q revoked\n", credentialWord(c.Kind), c.ID, credentialShown(c), acc.Name)
				return nil
			}
			now := time.Now()
			list, err := a.store.SMTPCredentials(cmd.Context(), acc.ID, now)
			if err != nil {
				return err
			}
			fmt.Printf("user name: %s\n", username)
			if len(list) == 0 {
				fmt.Printf("%q has no SMTP secrets; create one with: %s account smtp-secret %s%s --new\n",
					acc.Name, commandName(), shellQuote(acc.Name), userArg(cmd))
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tKIND\tSECRET\tCREATED\tEXPIRES\tLAST USED\tSTATE")
			for i := range list {
				c := &list[i]
				expires, used := "never", "never"
				if c.ExpiresAt != nil {
					expires = c.ExpiresAt.Local().Format(time.DateTime)
				}
				if c.LastUsedAt != nil {
					used = c.LastUsedAt.Local().Format(time.DateTime)
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Kind, credentialShown(c),
					c.CreatedAt.Local().Format(time.DateTime), expires, used, c.State(now))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&create, "new", false, "create a secret (or with --journal-address a journal address) and print it once")
	cmd.Flags().BoolVar(&journal, "journal-address", false, "with --new: create a journal address for Exchange Online instead of a secret")
	cmd.Flags().StringVar(&grace, "grace", "7d", "with --new: how long the current secret, or the current journal address with --journal-address, stays usable, 0 to 30d")
	cmd.Flags().Int64Var(&revoke, "revoke", 0, "revoke the secret or journal address with this ID")
	return cmd
}

// smtpSecretHint prints, for each smtp account in counts, that its secrets
// and journal addresses stay usable, which matters when who knows them
// should no longer deliver (#395 decision 9). who names whose knowledge it
// is about.
func smtpSecretHint(counts []store.SMTPCredentialCount, owner, who string) {
	for _, c := range counts {
		if c.N > 0 {
			fmt.Printf("hint: smtp account %q has %d usable SMTP secret(s), which %s may know and which keep working; rotate them with: %s account smtp-secret %s --user %s --new --grace 0\n",
				c.AccountName, c.N, who, commandName(), shellQuote(c.AccountName), shellQuote(owner))
		}
		if c.Journal > 0 {
			fmt.Printf("hint: smtp account %q has %d usable journal address(es), which %s may know and which keep receiving; rotate them with: %s account smtp-secret %s --user %s --new --journal-address --grace 0\n",
				c.AccountName, c.Journal, who, commandName(), shellQuote(c.AccountName), shellQuote(owner))
		}
	}
}
