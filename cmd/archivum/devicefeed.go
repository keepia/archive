package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/store"
)

// The feed of the offline copies on devices (pklnx/archivum#245).

func newDeviceFeedCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "device-feed",
		Short: "Manage the change feed of offline copies on devices",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "reset",
		Short: "Make every device sync its offline copy again",
		Long: `Make every device sync its offline copy again from the start. Run it after the
database was set back without restore-dump: a volume snapshot, a
point-in-time recovery, or data replaced inside the same database. A device
can then hold entries that are newer than the database. restore-dump does it
itself, and serve does it at its start in another or a newly created
database. Devices keep the files and texts that are still named. No mail and
no sign-in changes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			if err := a.store.NewOfflineEpoch(cmd.Context(), newLogger(a.cfg.LogLevel), store.EpochReset); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "device feed reset: every device syncs its offline copy again at its next check")
			return nil
		},
	})
	return cmd
}
