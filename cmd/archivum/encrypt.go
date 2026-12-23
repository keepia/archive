package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/store"
)

// The switch of an account's content encryption (#22, part 3a).

func newAccountEncryptCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "encrypt NAME on|off [--yes]",
		Short: "Switch the content encryption of an account's archived mail on or off",
		Long: `Switch the content encryption of an account on or off. With it on, the
subjects, addresses, bodies, attachment texts and envelopes of the account's
messages are stored sealed in the database (search still works); the
message files are encrypted by encryption at rest, which must be on.

  on    the account's existing messages are sealed in the background by the
        worker (status shows the progress and why it waits, if it does).
        An account that shares its group's message store first gets a store
        of its own; messages it shares with other accounts from before
        message stores wait for the storage split. The first switch on
        creates the content key.
  off   prints what becomes plaintext and changes nothing; with --yes, the
        account's messages are decrypted in the background. Refused while
        the customer group of the account's owner locks switching off
        (group set-encryption NAME --lock off unlocks it).

Written to the audit log as account.encryption; the end of the background
work as account.encryption_done.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var on bool
			switch strings.ToLower(args[1]) {
			case "on":
				on = true
			case "off":
			default:
				return fmt.Errorf("setting %q: want on or off", args[1])
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			acc, err := findAccount(cmd, a, args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			ctx := cmd.Context()
			if !on {
				st, err := a.store.AccountContentState(ctx, acc.ID)
				if err != nil {
					return err
				}
				if st.State == store.ContentOff || st.State == store.ContentDisabling {
					fmt.Fprintf(out, "account %q: content encryption is already %s\n", acc.Name, st.State)
					return nil
				}
				// A locked group refuses before anything is printed or
				// changed; the switch reads the lock again under its locks.
				if err := contentLockRefusal(acc.Name, a.store.ContentSwitchLock(ctx, acc.ID)); err != nil {
					return err
				}
			}
			if !on && !yes {
				st, err := a.store.AccountContentState(ctx, acc.ID)
				if err != nil {
					return err
				}
				rows, sealed, err := a.store.ContentAccountRows(ctx, st.Store)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "account %q: content encryption is %s; %d of its %d messages are sealed.\n", acc.Name, st.State, sealed, rows)
				fmt.Fprintln(out, "Switching off stores their subjects, addresses, bodies, attachment texts and envelopes")
				fmt.Fprintln(out, "in plaintext in the database again. Nothing was changed; run again with --yes to switch off.")
				return nil
			}
			// Switching on may create the first content key, wrapped with
			// the keyring of encryption at rest.
			var keyring *blobcrypt.Keyring
			if on {
				ar, err := openContentKeys(ctx, a, commandName())
				if err != nil {
					return err
				}
				defer ar.Close()
				keyring = ar.Keyring
			}
			e := cliAccountTarget(cliTargeted("account.encryption"), acc)
			sw, err := archive.SwitchContentEncryption(withCLIAudit(cmd, e), a.store, keyring, acc.ID, on)
			switch {
			case errors.Is(err, store.ErrContentUnchanged):
				st, serr := a.store.AccountContentState(ctx, acc.ID)
				if serr != nil {
					return err
				}
				fmt.Fprintf(out, "account %q: content encryption is already %s\n", acc.Name, st.State)
				return nil
			case err != nil:
				return contentLockRefusal(acc.Name, err)
			}
			if sw.KeyCreated {
				fmt.Fprintln(out, "content key created")
			}
			if sw.Separation != nil {
				fmt.Fprintf(out, "account %q gets its own message store (%d); its messages move there in the background\n", acc.Name, sw.Separation.To)
			}
			fmt.Fprintf(out, "account %q: content encryption %s (was %s); the worker converts its messages, status shows the progress\n",
				acc.Name, sw.To, sw.From)
			if on {
				// The conversion sends the plaintext as statement
				// parameters (the lexemes), so warn now, not only in status.
				l, err := a.store.PostgresLogSettings(ctx)
				if err != nil {
					return err
				}
				if l.LogsParameters() {
					fmt.Fprintln(out, postgresLogWarning(l))
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, `confirm "off", after what it prints`)
	return cmd
}

// contentLockRefusal turns a *store.ContentLockedError into the refusal
// that names the group and the command that unlocks it.
func contentLockRefusal(account string, err error) error {
	var locked *store.ContentLockedError
	if errors.As(err, &locked) {
		return fmt.Errorf("account %q: customer group %q locks switching content encryption off; nothing was changed (to unlock: %s group set-encryption %s --lock off)",
			account, locked.Group, commandName(), shellQuote(locked.Group))
	}
	return err
}

func newGroupSetEncryptionCmd() *cobra.Command {
	var def, lock, noOffline string
	cmd := &cobra.Command{
		Use:   "set-encryption NAME [--default on|off] [--lock on|off] [--no-offline-copies on|off]",
		Short: "Set a group's content encryption default, lock and offline copies",
		Long: `Set a customer group's content encryption settings (see account encrypt):

  --default on|off  new accounts of the group's users start with content
                    encryption on, with a message store of their own and
                    nothing to convert. It applies only to accounts created
                    while it is on: existing accounts, accounts without an
                    owner and accounts adopted later keep their state.
                    "on" needs encryption at rest on and creates the first
                    content key (it opens the keyring, so the archive key
                    must be configured); encryption disable refuses while a
                    group's default is on.
  --lock on|off     switching content encryption off is refused for every
                    account of the group's users, in the web UI, the API and
                    account encrypt. It neither switches accounts on nor
                    stops a switch off that already runs; those accounts are
                    named.
  --no-offline-copies on|off
                    "on": apps on a device cannot keep a copy of the group's
                    encrypted accounts, also while encryption is being
                    switched on or off. Copies that exist are deleted at the
                    device's next check. Reading online stays possible.

Give at least one of them. Each setting changed is written to the audit log
as group.encryption with its old and new value.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			parse := func(flag, v string) (*bool, error) {
				if !cmd.Flags().Changed(flag) {
					return nil, nil
				}
				switch strings.ToLower(v) {
				case "on":
					b := true
					return &b, nil
				case "off":
					b := false
					return &b, nil
				}
				return nil, fmt.Errorf("--%s %q: want on or off", flag, v)
			}
			defOn, err := parse("default", def)
			if err != nil {
				return err
			}
			lockOn, err := parse("lock", lock)
			if err != nil {
				return err
			}
			noOfflineOn, err := parse("no-offline-copies", noOffline)
			if err != nil {
				return err
			}
			if defOn == nil && lockOn == nil && noOfflineOn == nil {
				return errors.New("give at least one of --default on|off, --lock on|off and --no-offline-copies on|off")
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			g, err := findGroup(cmd, a, args[0])
			if err != nil {
				return err
			}
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			if defOn != nil {
				// The default on may create the first content key, wrapped
				// with the keyring of encryption at rest.
				var wrap store.ContentKeyWrap
				if *defOn {
					ar, err := openContentKeys(ctx, a, commandName())
					if err != nil {
						return err
					}
					defer ar.Close()
					wrap = archive.ContentKeyWrapFor(ar.Keyring)
				}
				c, err := a.store.SetGroupEncryption(withCLIAudit(cmd, cliTargeted("group.encryption")), g.ID, store.GroupEncryptionDefault, *defOn, wrap)
				if err != nil {
					return groupEncryptionError(g.Name, err)
				}
				switch {
				case !c.Changed:
					fmt.Fprintf(out, "group %q: the encryption default is already %s\n", g.Name, onOff(*defOn))
				case *defOn:
					if c.KeyCreated {
						fmt.Fprintln(out, "content key created")
					}
					fmt.Fprintf(out, "group %q: encryption default on; accounts created from now on start encrypted (existing accounts keep their state)\n", g.Name)
				default:
					fmt.Fprintf(out, "group %q: encryption default off; accounts created from now on start unencrypted (existing accounts keep their state)\n", g.Name)
				}
			}
			if lockOn != nil {
				c, err := a.store.SetGroupEncryption(withCLIAudit(cmd, cliTargeted("group.encryption")), g.ID, store.GroupEncryptionLock, *lockOn, nil)
				if err != nil {
					return groupEncryptionError(g.Name, err)
				}
				switch {
				case !c.Changed:
					fmt.Fprintf(out, "group %q: the encryption lock is already %s\n", g.Name, onOff(*lockOn))
				case *lockOn:
					fmt.Fprintf(out, "group %q: encryption lock on; switching content encryption off is refused for its accounts\n", g.Name)
					for _, d := range c.Disabling {
						fmt.Fprintf(out, "  account %q of %s is being switched off already; the lock does not stop that\n", d.Name, d.Owner)
					}
				default:
					fmt.Fprintf(out, "group %q: encryption lock off; the owners of its accounts can switch content encryption off\n", g.Name)
				}
			}
			if noOfflineOn != nil {
				c, err := a.store.SetGroupEncryption(withCLIAudit(cmd, cliTargeted("group.encryption")), g.ID, store.GroupNoOfflineCopies, *noOfflineOn, nil)
				if err != nil {
					return groupEncryptionError(g.Name, err)
				}
				switch {
				case !c.Changed:
					fmt.Fprintf(out, "group %q: no offline copies is already %s\n", g.Name, onOff(*noOfflineOn))
				case *noOfflineOn:
					fmt.Fprintf(out, "group %q: no offline copies on; devices delete their copies of its encrypted accounts at their next check\n", g.Name)
				default:
					fmt.Fprintf(out, "group %q: no offline copies off; devices can keep copies of its encrypted accounts\n", g.Name)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&def, "default", "", "on|off: new accounts of the group's users start with content encryption on")
	cmd.Flags().StringVar(&lock, "lock", "", "on|off: refuse switching content encryption off for the group's accounts")
	cmd.Flags().StringVar(&noOffline, "no-offline-copies", "", "on|off: rule out offline copies of the group's encrypted accounts")
	return cmd
}

// groupEncryptionError explains a refused group set-encryption.
func groupEncryptionError(group string, err error) error {
	var atRest *store.AtRestNotOnError
	switch {
	case errors.As(err, &atRest):
		return fmt.Errorf("group %q: the encryption default needs encryption at rest on: %w", group, err)
	case errors.Is(err, store.ErrNoContentKey):
		return fmt.Errorf("group %q: %w", group, err)
	}
	return err
}
