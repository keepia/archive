package main

import (
	"errors"
	"fmt"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/store"
)

// Access by address (pklnx/archivum#128) on the command line: the operator
// lists and removes entries. Only the account's owner gives or changes one,
// on the account's page or through the API; no command does.

func newAccountAccessCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "access NAME",
		Short: "List who reads an smtp account's mail by address",
		Long: `List the access by address of an smtp (journal) account: who reads the mail of
which address, and in which period (days in UTC, the last day included).
Only the account's owner gives or changes access, on the account's page;
remove an entry with: account access-remove ID.`,
		Args: cobra.ExactArgs(1),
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
			if acc.Kind != store.KindSMTP {
				return fmt.Errorf("account %q is not an smtp account; access by address exists only for smtp accounts", acc.Name)
			}
			entries, err := a.store.AccountAddressAccess(cmd.Context(), []int64{acc.ID})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(entries[acc.ID]) == 0 {
				fmt.Fprintf(out, "no access by address on %q\n", acc.Name)
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tUSER\tADDRESS\tFROM\tUNTIL\tSOURCE")
			for _, e := range entries[acc.ID] {
				until := e.Until
				if until == "" {
					until = "open"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.User, e.Address, e.From, until, e.Source)
			}
			return tw.Flush()
		},
	}
}

func newAccountAccessRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "access-remove ID",
		Short: "Remove an entry of access by address",
		Long: `Remove an entry of access by address (see: account access NAME). The reader's
next request no longer sees its mail. Recorded in the audit log as
account.access_remove with the reason operator.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("%q is not an entry ID (see: %s account access NAME)", args[0], commandName())
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			entry, err := a.store.GetAddressAccessEntry(cmd.Context(), id)
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no entry %d of access by address", id)
			}
			if err != nil {
				return err
			}
			acc, err := a.store.GetAccount(cmd.Context(), entry.AccountID)
			if err != nil {
				return err
			}
			e := cliAccountTarget(cliTargeted("account.access_remove"), acc)
			removed, err := a.store.RemoveAddressAccess(withCLIAudit(cmd, e), id, nil, "operator")
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no entry %d of access by address", id)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "access of %q to %s on %q removed\n", removed.User, removed.Address, acc.Name)
			return nil
		},
	}
}

// printAddressAccessEnded prints the entries of access by address a group
// or owner change ended, from its audit entry.
func printAddressAccessEnded(cmd *cobra.Command, e *store.AuditEntry) {
	for _, x := range store.AddressAccessEnded(e) {
		fmt.Fprintf(cmd.OutOrStdout(), "access by address ended: %d %s on %s/%s for %s\n", x.Entry, x.Address, x.Owner, x.Account, x.User)
	}
}
