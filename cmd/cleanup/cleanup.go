// Package cleanup provides the cleanup command.
package cleanup

import (
	"context"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs/operations"
	"github.com/spf13/cobra"
)

var keepNewestVersions int

func init() {
	cmd.Root.AddCommand(commandDefinition)
	commandDefinition.Flags().IntVar(&keepNewestVersions, "keep-newest-versions", 0, "Keep this many data versions of each object (S3)")
}

var commandDefinition = &cobra.Command{
	Use:   "cleanup remote:path",
	Short: `Clean up the remote if possible.`,
	Long: `Clean up the remote if possible.  Empty the trash or delete old file
versions. Not supported by all remotes.

With --keep-newest-versions N, keep the newest N data versions of each
object under an unfiltered S3 bucket or directory. N must be positive and includes
the current data version if the object is live. Delete markers and the S3
null version are preserved. This mode only removes old versions and can
be previewed with --dry-run.`,
	Annotations: map[string]string{
		"versionIntroduced": "v1.31",
		"groups":            "Important",
	},
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(1, 1, command, args)
		fsrc := cmd.NewFsSrc(args)
		cmd.Run(true, false, command, func() error {
			if command.Flags().Changed("keep-newest-versions") {
				return operations.CleanUpVersions(context.Background(), fsrc, keepNewestVersions)
			}
			return operations.CleanUp(context.Background(), fsrc)
		})
	},
}
