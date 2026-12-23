package main

import (
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/store"
)

// Customer groups (#470): one instance serves several customers. Every
// user belongs to one group, every account to its owner's; shares stay
// inside a group.

func newGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "group",
		Short: "Manage customer groups",
		Long: `Manage customer groups. Every user belongs to exactly one group and every
account to its owner's group. Users share accounts only with users of their
own group and never see names of other groups' users.

An instance starts with one group, "Default". While it is the only one,
nothing changes for anyone. Move users with: user set-group NAME GROUP

Each group has a deduplication setting: with it, the group's accounts share
one copy of a message they all archived; without it (the default), every
account keeps its own copy. It is chosen when the group is set up and is
fixed for good when the first account enters the group.`,
	}
	cmd.AddCommand(newGroupAddCmd(), newGroupListCmd(), newGroupRenameCmd(), newGroupRemoveCmd(), newGroupSetQuotaCmd(),
		newGroupSetDeduplicateCmd(), newGroupSetEncryptionCmd())
	return cmd
}

func newGroupAddCmd() *cobra.Command {
	var deduplicate bool
	cmd := &cobra.Command{
		Use:   "add NAME",
		Short: "Create a customer group",
		Long: `Create a customer group. With --deduplicate, the group's accounts share one
copy of a message they all archived (one row and one file); without it, every
account keeps its own copy. The setting can be changed with group
set-deduplicate until the first account enters the group, never afterwards.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if err := store.ValidateGroupName(name); err != nil {
				return err
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			if _, err := a.store.CreateGroupWith(withCLIAudit(cmd, cliTargeted("group.add")), name, deduplicate); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("a group named %q already exists", name)
				}
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "group %q created, deduplication %s\n", name, onOff(deduplicate))
			return nil
		},
	}
	cmd.Flags().BoolVar(&deduplicate, "deduplicate", false, "share one copy of a message among the group's accounts (fixed at the group's first account)")
	return cmd
}

func newGroupSetDeduplicateCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "set-deduplicate NAME on|off [--yes]",
		Short: "Choose a group's deduplication setting",
		Long: `Change whether the group's accounts share one copy of a message they all
archived. For a new group this works only until the first account enters
the group; after that the setting is fixed for good, also when all accounts
have left.

A group that already had accounts when message stores were introduced
waits for its choice (group list: "waiting"; status names it). Until then
its accounts share one copy, as before. The choice is fixed when made:

  on    the accounts keep sharing one copy. Nothing else changes.
  off   prints what it costs and changes nothing; with --yes, every account
        of the group gets its own message store, and the storage split then
        copies each message several of them hold, in the background (status
        shows the progress). Messages one account holds stay as they are.

Written to the audit log as group.deduplicate.`,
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
			g, err := findGroup(cmd, a, args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if g.Waiting() {
				return chooseDeduplicate(cmd, a, g, on, yes)
			}
			changed, err := a.store.SetGroupDeduplicate(withCLIAudit(cmd, cliTargeted("group.deduplicate")), g.ID, on)
			switch {
			case errors.Is(err, store.ErrGroupSettingFixed):
				return fmt.Errorf("group %q: the deduplication setting is fixed, an account has entered the group", g.Name)
			case errors.Is(err, store.ErrGroupWaiting):
				// It waits since it was read: an upgrade in between.
				return chooseDeduplicate(cmd, a, g, on, yes)
			case err != nil:
				return err
			}
			if !changed {
				fmt.Fprintf(out, "group %q already has deduplication %s\n", g.Name, onOff(on))
				return nil
			}
			fmt.Fprintf(out, "group %q: deduplication %s\n", g.Name, onOff(on))
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, `confirm "off" for a group that waits for its choice, after its estimate`)
	return cmd
}

// chooseDeduplicate makes the choice of a waiting group. "off" without
// yes prints its estimate and changes nothing.
func chooseDeduplicate(cmd *cobra.Command, a *app, g *store.Group, on, yes bool) error {
	out := cmd.OutOrStdout()
	if !on && !yes {
		est, err := a.store.EstimateChoice(cmd.Context(), g.ID)
		if errors.Is(err, store.ErrNotWaiting) {
			return fmt.Errorf("group %q: the deduplication setting is fixed, its choice was made", g.Name)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "group %q waits for its deduplication choice. \"off\" gives each of its %d account(s) its own message store;\n",
			g.Name, est.Accounts)
		fmt.Fprintf(out, "the storage split then writes %d copies (%s) of %d message(s) several of them hold.\n",
			est.Copies, humanBytes(est.Bytes), est.Messages)
		fmt.Fprintf(out, "Nothing changed. To choose it (fixed for good): %s group set-deduplicate %s off --yes\n", commandName(), shellQuote(g.Name))
		return nil
	}
	err := a.store.ChooseGroupDeduplicate(withCLIAudit(cmd, cliTargeted("group.deduplicate")), g.ID, on)
	if errors.Is(err, store.ErrNotWaiting) {
		return fmt.Errorf("group %q: the deduplication setting is fixed, its choice was made", g.Name)
	}
	if err != nil {
		return err
	}
	if on {
		fmt.Fprintf(out, "group %q: deduplication on (fixed)\n", g.Name)
		return nil
	}
	fmt.Fprintf(out, "group %q: deduplication off (fixed); its accounts get their own message stores and the storage split runs in the background (%s status)\n",
		g.Name, commandName())
	return nil
}

// onOff spells a setting.
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// dedupState is the DEDUPLICATE column of group list: on or off, with
// "(fixed)" once an account entered the group, or "waiting".
func dedupState(g *store.Group) string {
	if g.Waiting() {
		return "waiting"
	}
	s := onOff(*g.Deduplicate)
	if g.DeduplicateFixedAt != nil {
		s += " (fixed)"
	}
	return s
}

func newGroupListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List customer groups",
		Long: `List customer groups with their users, accounts, deduplication setting
(DEDUPLICATE: on or off, "(fixed)" once an account entered the group;
"waiting" for a group that waits for its choice), storage quota (QUOTA, "-"
without one), storage used (USED: message bytes, counted once per stored
copy, as in usage; "-" before the first snapshot) and quota state (STATE:
ok, warn, full or overflow), when it was created, its encryption default
for new accounts (ENC-DEFAULT), whether it locks switching content
encryption off (ENC-LOCK) and whether it rules out offline copies of its
encrypted accounts (NO-OFFLINE); see group set-encryption.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			groups, err := a.store.ListGroups(cmd.Context())
			if err != nil {
				return err
			}
			usage, err := groupStorage(cmd.Context(), a)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tUSERS\tACCOUNTS\tDEDUPLICATE\tQUOTA\tUSED\tSTATE\tCREATED\tENC-DEFAULT\tENC-LOCK\tNO-OFFLINE")
			for _, g := range groups {
				u := usage[g.ID]
				quota, used, state := "-", "-", u.State
				if u.QuotaBytes != nil {
					quota = humanBytes(*u.QuotaBytes)
				}
				if u.SnapshotAt != nil {
					used = humanBytes(u.Bytes)
				}
				if state == "" {
					state = "ok"
				}
				fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", g.Name, g.Users, g.Accounts, dedupState(&g), quota, used, state,
					g.CreatedAt.Local().Format(time.DateOnly), onOff(g.EncryptionDefault), onOff(g.EncryptionLocked), onOff(g.NoOfflineCopies))
			}
			return w.Flush()
		},
	}
}

func newGroupRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename NAME NEW-NAME",
		Short: "Rename a customer group",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[1])
			if err := store.ValidateGroupName(name); err != nil {
				return err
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
			if err := a.store.RenameGroup(withCLIAudit(cmd, cliTargeted("group.rename")), g.ID, name); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("a group named %q already exists", name)
				}
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "group %q is now %q\n", g.Name, name)
			return nil
		},
	}
}

func newGroupRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove NAME",
		Short: "Remove a customer group without users",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			g, err := findGroup(cmd, a, args[0])
			if err != nil {
				return err
			}
			err = a.store.DeleteGroup(withCLIAudit(cmd, cliTargeted("group.remove")), g.ID)
			switch {
			case errors.Is(err, store.ErrGroupHeld):
				return fmt.Errorf("group %q stays: a legal hold names it (holds are released, never deleted)", g.Name)
			case errors.Is(err, store.ErrGroupInUse):
				return fmt.Errorf("group %q still has users; move them first with: %s user set-group NAME GROUP", g.Name, commandName())
			case errors.Is(err, store.ErrLastGroup):
				return fmt.Errorf("group %q is the last group; every user needs one", g.Name)
			case err != nil:
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "group %q removed\n", g.Name)
			return nil
		},
	}
}

func newUserSetGroupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-group NAME GROUP",
		Short: "Move a user into another customer group",
		Long: `Move a user into another customer group, with the accounts they own. Every
share that would then cross groups ends: the user's accounts shared with
users of the old group, and old-group accounts shared with the user. Every
auditor grant of the user, as auditor or as owner, that would cross groups
is revoked, and the auditor's sessions on it end. Every entry of access by
address that would cross groups ends too. The ended shares, revoked grants
and ended entries are printed and recorded in the audit log.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, u, err := loadUser(cmd, args[0])
			if err != nil {
				return err
			}
			defer a.close()
			g, err := findGroup(cmd, a, args[1])
			if err != nil {
				return err
			}
			e := cliUserTarget(cliTargeted("user.group_change"), u)
			c, err := a.store.SetUserGroup(withCLIAudit(cmd, e), u.ID, g.ID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !c.Changed {
				fmt.Fprintf(out, "%q already is in group %q\n", u.Name, g.Name)
				return nil
			}
			fmt.Fprintf(out, "%q moved from group %q to %q\n", u.Name, c.From, c.To)
			for _, s := range c.Ended {
				fmt.Fprintf(out, "share ended: %s/%s with %s\n", s.Owner, s.Account, s.User)
			}
			for _, g := range c.GrantsRevoked {
				fmt.Fprintf(out, "auditor grant revoked: %d %q of %s to %s\n", g.ID, g.Label, g.Owner, g.Auditor)
			}
			printAddressAccessEnded(cmd, e)
			return nil
		},
	}
}

// findGroup looks up a group by name, regardless of case.
func findGroup(cmd *cobra.Command, a *app, name string) (*store.Group, error) {
	g, err := a.store.GetGroupByName(cmd.Context(), name)
	if errors.Is(err, store.ErrUnknownGroup) {
		return nil, fmt.Errorf("group %q not found (see: %s group list)", strings.TrimSpace(name), commandName())
	}
	return g, err
}

// groupNames maps group IDs to names.
func groupNames(cmd *cobra.Command, a *app) (map[int64]string, error) {
	groups, err := a.store.ListGroups(cmd.Context())
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(groups))
	for _, g := range groups {
		out[g.ID] = g.Name
	}
	return out, nil
}

// userGroupNames maps user IDs to the names of their groups.
func userGroupNames(cmd *cobra.Command, a *app) (map[int64]string, error) {
	groups, err := groupNames(cmd, a)
	if err != nil {
		return nil, err
	}
	users, err := a.store.ListUsers(cmd.Context())
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(users))
	for _, u := range users {
		out[u.ID] = groups[u.GroupID]
	}
	return out, nil
}

// ownerGroup is the group of an account's owner, "-" without an owner.
func ownerGroup(groups map[int64]string, owner *int64) string {
	if owner == nil {
		return "-"
	}
	if g, ok := groups[*owner]; ok {
		return g
	}
	return "-"
}
