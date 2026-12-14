package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/blobcrypt"
	"github.com/keepia/archive/internal/store"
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
        account's messages are decrypted in the background.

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
			if !on && !yes {
				st, err := a.store.AccountContentState(ctx, acc.ID)
				if err != nil {
					return err
				}
				if st.State == store.ContentOff || st.State == store.ContentDisabling {
					fmt.Fprintf(out, "account %q: content encryption is already %s\n", acc.Name, st.State)
					return nil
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
				return err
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
