//go:build !plan9 && !js && !aix

// Package tui implements a full screen terminal user interface for rclone
package tui

import (
	"context"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/flags"
	"github.com/rclone/rclone/lib/atexit"
	"github.com/spf13/cobra"
)

var (
	readOnly bool
	theme    = "auto"
)

func init() {
	cmd.Root.AddCommand(commandDefinition)
	cmdFlags := commandDefinition.Flags()
	flags.BoolVarP(cmdFlags, &readOnly, "read-only", "", false, "Don't allow any changes to remotes or to the config", "")
	flags.StringVarP(cmdFlags, &theme, "theme", "", theme, "Colours to use: auto, dark or light", "")
}

var commandDefinition = &cobra.Command{
	Use:   "tui [remote:path [remote:path]]",
	Short: `Browse remotes and transfer files in a terminal user interface.`,
	Long: `This shows a full screen terminal user interface with two panes. Each
pane shows a directory on a remote or on the local disk, or the list of
remotes.

You can browse, copy, move, sync, delete and rename files, and set up
new remotes. Copy, move and sync go from the active pane to the other
pane. They run as background jobs, so you can keep working while they
run. Press ` + "`w`" + ` to see the jobs and cancel them.

With no arguments the left pane shows the list of remotes and the
right pane shows the current directory. You can give one or two paths
to open instead:

` + "```console" + `
rclone tui
rclone tui drive:Photos
rclone tui drive:Photos /home/user/Pictures
` + "```" + `

Actions that delete data, such as delete and sync, always ask first.
Sync first does a dry run and shows what would be copied and deleted.
Each confirmation shows the equivalent rclone command.

Global flags apply to every job. For example ` + "`--transfers`" + `,
` + "`--bwlimit`" + ` and the filter flags work as usual, and with
` + "`--dry-run`" + ` nothing is changed. Use ` + "`--read-only`" + ` to
turn off all actions that change things.

Press ` + "`/`" + ` to filter a pane by name. Plain text matches part of a name,
` + "`*.jpg`" + ` is a glob, ` + "`~^IMG`" + ` is a regular expression and a leading
` + "`!`" + ` shows the names that do not match.

Press ` + "`f`" + ` to find names in the directory and every directory below
it. It takes the same text as the filter. The results show in the pane
with their paths, and the usual keys work on them. Copy and move keep
the paths under the destination.

The colours follow the background of the terminal. Use
` + "`--theme dark`" + ` or ` + "`--theme light`" + ` if the terminal does not report it.

The log is kept in memory while the user interface runs. Press ` + "`L`" + ` to
see it. Errors are printed again when rclone tui exits.

Press ` + "`?`" + ` for help and ` + "`:`" + ` to find any command by name. The keys are:

` + "```text" + `
` + helpText() + "```" + `
`,
	Annotations: map[string]string{
		"versionIntroduced": "v1.77",
		"groups":            "Copy,Sync,Filter,Listing,Important",
	},
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(0, 2, command, args)
		ci := fs.GetConfig(context.Background())
		// The progress display and interactive prompts would draw over the screen
		ci.Progress = false
		ci.Interactive = false
		cmd.Run(false, false, command, func() error {
			return run(context.Background(), args)
		})
	},
}

// startLocations works out what the panes show first
func startLocations(args []string) (left, right location, err error) {
	right, err = parseLocation(".")
	if err != nil {
		return left, right, err
	}
	if len(args) == 0 {
		return remotesLocation, right, nil
	}
	if left, err = parseLocation(args[0]); err != nil {
		return left, right, err
	}
	if len(args) > 1 {
		right, err = parseLocation(args[1])
	}
	return left, right, err
}

func run(ctx context.Context, args []string) error {
	left, right, err := startLocations(args)
	if err != nil {
		return err
	}
	// Ask for the config password, if any, before the screen is taken over
	_ = config.LoadedData()

	a := newApp(ctx, left, right)
	a.readOnly = readOnly
	if err := a.setTheme(theme); err != nil {
		return err
	}
	if ci := fs.GetConfig(ctx); ci.BwLimit.String() != "off" {
		a.bwlimit = ci.BwLimit.String()
	}

	stopLogs := a.logs.capture()
	defer stopLogs()

	p := tea.NewProgram(a, tea.WithContext(ctx))
	a.send = p.Send
	// Restore the terminal if rclone exits because of a signal or a fatal error
	handle := atexit.Register(p.Kill)
	defer atexit.Unregister(handle)
	defer a.stopAllServices()

	if _, err := p.Run(); err != nil && err != tea.ErrProgramKilled {
		return fmt.Errorf("tui: %w", err)
	}
	if n := a.logs.errorCount(); n > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "rclone tui: %d errors were logged, shown below.\n", n)
	}
	return nil
}
