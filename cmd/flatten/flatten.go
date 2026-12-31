// Package flatten provides the flatten command.
package flatten

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/flags"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/errcount"
	"github.com/rclone/rclone/lib/transform"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"golang.org/x/text/unicode/norm"
)

// duplicatesMode is what to do with files which have the same name
type duplicatesMode = fs.Enum[duplicatesChoices]

const (
	duplicatesSkip duplicatesMode = iota
	duplicatesRename
)

type duplicatesChoices struct{}

func (duplicatesChoices) Choices() []string {
	return []string{
		duplicatesSkip:   "skip",
		duplicatesRename: "rename",
	}
}

var duplicates = duplicatesSkip

func init() {
	cmd.Root.AddCommand(commandDefinition)
	cmdFlags := commandDefinition.Flags()
	flags.FVarP(cmdFlags, &duplicates, "duplicates", "", "What to do with source files which have the same name: "+duplicates.Help(), "")
}

var commandDefinition = &cobra.Command{
	Use:   "flatten source:path dest:path",
	Short: `Copy files from source into a single directory on dest.`,
	// Note: "|" will be replaced by backticks below
	Long: strings.ReplaceAll(`Copy all the files in source:path and its subdirectories directly into
dest:path, without recreating the directory structure. Does not
transfer files that are identical on source and destination, and
doesn't delete files from the destination.

For example, if the source contains these files

|||text
2024/beach.jpg
2024/party/cake.jpg
2025/snow.jpg
|||

Then this command

|||sh
rclone flatten source:path dest:path
|||

Copies them to

|||text
beach.jpg
cake.jpg
snow.jpg
|||

### Duplicate names

Files in different source directories can have the same name. Use
|--duplicates| to choose what happens to them:

- |--duplicates skip| - copy the first file and skip the others, logging
  a NOTICE for each one skipped. This is the default.
- |--duplicates rename| - copy all the files, adding |-1|, |-2|, etc to
  the names of the second and subsequent files, so |file.txt| becomes
  |file-1.txt|.

Files are taken in order of their full source path, so running the same
command again on an unchanged source gives the same names. Adding or
removing source files can change which file gets which name.

Names which differ only in case count as the same if the destination is
case insensitive.

This only looks for duplicates in the source. As with
[copy](/commands/rclone_copy/), a file which is already on the
destination will be overwritten by a different source file with the same
name. Use |--ignore-existing| or |--immutable| to prevent this.

### Limitations

The source and destination must not overlap, unless the destination is
excluded with a filter rule.

|--name-transform| is not supported.

**Note**: Use the |--dry-run| or the |--interactive|/|-i| flag to test without
copying anything.
`, "|", "`"),
	Annotations: map[string]string{
		"versionIntroduced": "v1.77",
		"groups":            "Copy,Filter,Listing,Important",
	},
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(2, 2, command, args)
		fsrc, fdst := cmd.NewFsSrcDst(args)
		cmd.Run(true, true, command, func() error {
			return flatten(context.Background(), fdst, fsrc, duplicates)
		})
	},
}

// file is a source file and the name to give it on the destination
type file struct {
	src string
	dst string
}

// nameFiles chooses a unique destination name for each of the source paths.
//
// Names are compared after passing them through fold.
func nameFiles(remotes []string, mode duplicatesMode, fold func(string) string) (files []file) {
	remotes = slices.Clone(remotes)
	slices.Sort(remotes)
	// Some backends can have several files with the same path
	remotes = slices.Compact(remotes)

	// Renamed files must not take a name used by any source file
	taken := make(map[string]struct{}, len(remotes))
	for _, remote := range remotes {
		taken[fold(path.Base(remote))] = struct{}{}
	}

	first := make(map[string]string, len(remotes)) // first source path for each name
	suffix := map[string]int{}                     // last suffix used for each name
	for _, remote := range remotes {
		leaf := path.Base(remote)
		key := fold(leaf)
		firstRemote, isDuplicate := first[key]
		if !isDuplicate {
			first[key] = remote
			files = append(files, file{src: remote, dst: leaf})
			continue
		}
		if mode == duplicatesSkip {
			fs.Logf(remote, "Skipping as it has the same name as %q", firstRemote)
			continue
		}
		for {
			suffix[key]++
			newLeaf := transform.SuffixKeepExtension(leaf, fmt.Sprintf("-%d", suffix[key]))
			if _, found := taken[fold(newLeaf)]; !found {
				taken[fold(newLeaf)] = struct{}{}
				files = append(files, file{src: remote, dst: newLeaf})
				break
			}
		}
	}
	return files
}

// flatten copies all the files in fsrc into the root of fdst
func flatten(ctx context.Context, fdst, fsrc fs.Fs, mode duplicatesMode) error {
	if transform.Transforming(ctx) {
		return fserrors.FatalError(errors.New("can't use --name-transform with flatten"))
	}
	if operations.OverlappingFilterCheck(ctx, fdst, fsrc) {
		return fserrors.FatalError(fs.ErrorOverlapping)
	}

	// ListFn may call the callback concurrently
	var remotes []string
	var mu sync.Mutex
	err := operations.ListFn(ctx, fsrc, func(o fs.Object) {
		mu.Lock()
		defer mu.Unlock()
		remotes = append(remotes, o.Remote())
	})
	if err != nil {
		return fmt.Errorf("failed to list source: %w", err)
	}

	fold := norm.NFC.String
	if fdst.Features().CaseInsensitive {
		fold = func(s string) string {
			return strings.ToLower(norm.NFC.String(s))
		}
	}

	ec := errcount.New()
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(fs.GetConfig(ctx).Transfers)
	for _, f := range nameFiles(remotes, mode, fold) {
		if gCtx.Err() != nil {
			break
		}
		g.Go(func() error {
			err := operations.CopyFile(gCtx, fdst, fsrc, f.dst, f.src)
			if fserrors.IsFatalError(err) {
				return err
			}
			if err != nil {
				fs.Errorf(f.src, "Failed to flatten: %v", err)
				ec.Add(err)
			}
			return nil
		})
	}
	ec.Add(g.Wait())
	return ec.Err("not all files copied successfully")
}
