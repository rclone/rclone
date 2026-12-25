//go:build !plan9 && !js && !aix

// Package ncdu implements a text based user interface for exploring a remote
package ncdu

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"reflect"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"
	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/cmd/ncdu/scan"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/operations"
	"github.com/spf13/cobra"
)

func init() {
	cmd.Root.AddCommand(commandDefinition)
}

var commandDefinition = &cobra.Command{
	Use:   "ncdu remote:path",
	Short: `Explore a remote with a text based user interface.`,
	Long: `This displays a text based user interface allowing the navigation of a
remote. It is most useful for answering the question - "What is using
all my disk space?".

{{< asciinema 157793 >}}

To make the user interface it first scans the entire remote given and
builds an in memory representation.  rclone ncdu can be used during
this scanning phase and you will see it building up the directory
structure as it goes along.

You can interact with the user interface using key presses,
press '?' to toggle the help on and off. The supported keys are:

` + "```text" + `
` + strings.Join(helpText()[1:], "\n") + `
` + "```" + `

Listed files/directories may be prefixed by a one-character flag,
some of them combined with a description in brackets at end of line.
These flags have the following meaning:

` + "```text" + `
e means this is an empty directory, i.e. contains no files (but
  may contain empty subdirectories)
~ means this is a directory where some of the files (possibly in
  subdirectories) have unknown size, and therefore the directory
  size may be underestimated (and average size inaccurate, as it
  is average of the files with known sizes).
. means an error occurred while reading a subdirectory, and
  therefore the directory size may be underestimated (and average
  size inaccurate)
! means an error occurred while reading this directory
` + "```" + `

This an homage to the [ncdu tool](https://dev.yorhel.nl/ncdu) but for
rclone remotes.  It is missing lots of features at the moment
but is useful as it stands. Unlike ncdu it does not show excluded files.

Note that it might take some time to delete big files/directories. The
UI won't respond in the meantime since the deletion is done synchronously.

For a non-interactive listing of the remote, see the
[tree](/commands/rclone_tree/) command. To just get the total size of
the remote you can also use the [size](/commands/rclone_size/) command.`,
	Annotations: map[string]string{
		"versionIntroduced": "v1.37",
		"groups":            "Filter,Listing",
	},
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(1, 1, command, args)
		fsrc := cmd.NewFsSrc(args)
		cmd.Run(false, false, command, func() error {
			return NewUI(fsrc).Run()
		})
	},
}

// helpText returns help text for ncdu
func helpText() (tr []string) {
	tr = []string{
		"rclone ncdu",
		" ↑,↓ or k,j to Move",
		" →,l to enter",
		" ←,h to return",
		" g toggle graph",
		" c toggle counts",
		" a toggle average size in directory",
		" m toggle modified time",
		" u toggle human-readable format",
		" n,s,C,A,M sort by name,size,count,asize,mtime",
		" d delete file/directory",
		" v select file/directory",
		" V enter visual select mode",
		" D delete selected files/directories",
	}
	if !clipboard.Unsupported {
		tr = append(tr, " y copy current path to clipboard")
	}
	tr = append(tr, []string{
		" Y display current path",
		" ^L refresh screen (fix screen corruption)",
		" r recalculate file sizes",
		" ? to toggle help on and off",
		" ESC to close the menu box",
		" q/^c to quit",
	}...)
	return
}

// UI contains the state of the user interface
type UI struct {
	s                  *screen
	f                  fs.Fs     // fs being displayed
	cancel             func()    // cancel the current scanning process
	fsName             string    // human name of Fs
	root               *scan.Dir // root directory
	d                  *scan.Dir // current directory being displayed
	path               string    // path of current directory
	showBox            bool      // whether to show a box
	boxText            []string  // text to show in box
	boxMenu            []string  // box menu options
	boxMenuButton      int
	boxMenuHandler     func(fs fs.Fs, path string, option int) (string, error)
	entries            fs.DirEntries // entries of current directory
	sortPerm           []int         // order to display entries in after sorting
	invSortPerm        []int         // inverse order
	dirListHeight      int           // height of listing
	listing            bool          // whether listing is in progress
	showGraph          bool          // toggle showing graph
	showCounts         bool          // toggle showing counts
	showDirAverageSize bool          // toggle average size
	showModTime        bool          // toggle showing timestamps
	humanReadable      bool          // toggle human-readable format
	visualSelectMode   bool          // toggle visual selection mode
	sortByName         int8          // +1 for normal (lexical), 0 for off, -1 for reverse
	sortBySize         int8          // +1 for normal (largest first), 0 for off, -1 for reverse (smallest first)
	sortByCount        int8
	sortByAverageSize  int8
	sortByModTime      int8              // +1 for normal (newest first), 0 for off, -1 for reverse (oldest first)
	dirPosMap          map[string]dirPos // store for directory positions
	selectedEntries    map[string]dirPos // selected entries of current directory

	scans    int            // number of scans started, to ignore messages from old scans
	rootChan chan *scan.Dir // root directory of the current scan
	errChan  chan error     // end of the current scan
	updated  chan struct{}  // changes from the current scan
	err      error          // error that stopped the UI
	deleting *deletion      // deletion of the selected entries in progress
	deferred []tea.Msg      // messages that arrived while deleting
}

// Where we have got to in the directory listing
type dirPos struct {
	entry  int
	offset int
}

// Colours of the text, as ANSI colour numbers or hex
const (
	colorRed         = "9"
	colorYellow      = "11"
	colorLightYellow = "#ffffe0"
)

// cellStyle is how a cell is drawn. An empty colour is the terminal default.
type cellStyle struct {
	fg, bg  string
	reverse bool
}

var styleDefault cellStyle

// Foreground returns the style with the text colour c
func (s cellStyle) Foreground(c string) cellStyle {
	s.fg = c
	return s
}

// Background returns the style with the background colour c
func (s cellStyle) Background(c string) cellStyle {
	s.bg = c
	return s
}

// Reverse returns the style with the colours swapped or not
func (s cellStyle) Reverse(reverse bool) cellStyle {
	s.reverse = reverse
	return s
}

func (s cellStyle) render(text string) string {
	ls := lipgloss.NewStyle().Reverse(s.reverse)
	if s.fg != "" {
		ls = ls.Foreground(lipgloss.Color(s.fg))
	}
	if s.bg != "" {
		ls = ls.Background(lipgloss.Color(s.bg))
	}
	return ls.Render(text)
}

// cell is one character cell of the screen
type cell struct {
	text  string // one grapheme cluster
	width int    // number of cells that text uses
	style cellStyle
}

// screen holds the cells of a frame until Bubble Tea shows it
type screen struct {
	w, h  int
	cells []cell
}

// Size returns the width and height of the screen
func (s *screen) Size() (int, int) {
	return s.w, s.h
}

// resize sets the size of the screen and clears it
func (s *screen) resize(w, h int) {
	s.w, s.h = w, h
	s.cells = make([]cell, w*h)
	s.Clear()
}

// Clear fills the screen with spaces
func (s *screen) Clear() {
	for i := range s.cells {
		s.cells[i] = cell{text: " ", width: 1}
	}
}

// SetContent puts the grapheme cluster text in the cell at x, y.
// Cells outside the screen are ignored.
func (s *screen) SetContent(x, y int, text string, style cellStyle) {
	if x < 0 || x >= s.w || y < 0 || y >= s.h {
		return
	}
	s.cells[y*s.w+x] = cell{text: text, width: ansi.WcWidth.StringWidth(text), style: style}
}

// String returns the screen as styled lines of text
func (s *screen) String() string {
	var out, run strings.Builder
	for y := range s.h {
		if y > 0 {
			out.WriteByte('\n')
		}
		runStyle := styleDefault
		for x := 0; x < s.w; x++ {
			c := s.cells[y*s.w+x]
			if c.style != runStyle {
				out.WriteString(runStyle.render(run.String()))
				run.Reset()
				runStyle = c.style
			}
			// Control characters and wide characters that don't fit
			// are shown as a space, so the columns stay in place.
			if c.width < 1 || x+c.width > s.w {
				c.text, c.width = " ", 1
			}
			run.WriteString(c.text)
			x += c.width - 1
		}
		out.WriteString(runStyle.render(run.String()))
		run.Reset()
	}
	return out.String()
}

// Print a string
func (u *UI) Print(x, y int, style cellStyle, msg string) {
	for msg != "" {
		g, width := ansi.FirstGraphemeCluster(msg, ansi.WcWidth)
		msg = msg[len(g):]
		u.s.SetContent(x, y, g, style)
		x += width
	}
}

// Printf a string
func (u *UI) Printf(x, y int, style cellStyle, format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	u.Print(x, y, style, s)
}

// Line prints a string to given xmax, with given space
func (u *UI) Line(x, y, xmax int, style cellStyle, spacer rune, msg string) {
	for msg != "" {
		g, width := ansi.FirstGraphemeCluster(msg, ansi.WcWidth)
		msg = msg[len(g):]
		u.s.SetContent(x, y, g, style)
		x += width
		if x >= xmax {
			return
		}
	}
	for ; x < xmax; x++ {
		u.s.SetContent(x, y, string(spacer), style)
	}
}

// Linef a string
func (u *UI) Linef(x, y, xmax int, style cellStyle, spacer rune, format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	u.Line(x, y, xmax, style, spacer, s)
}

// LineOptions Print line of selectable options
func (u *UI) LineOptions(x, y, xmax int, style cellStyle, options []string, selected int) {
	for x := x; x < xmax; x++ {
		u.s.SetContent(x, y, " ", style) // fill
	}
	x += ((xmax - x) - lineOptionLength(options)) / 2 // center

	for i, o := range options {
		u.s.SetContent(x, y, " ", style)
		x++

		ostyle := style
		if i == selected {
			ostyle = styleDefault
		}

		u.s.SetContent(x, y, "<", ostyle)
		x++

		for o != "" {
			g, width := ansi.FirstGraphemeCluster(o, ansi.WcWidth)
			o = o[len(g):]
			u.s.SetContent(x, y, g, ostyle)
			x += width
		}

		u.s.SetContent(x, y, ">", ostyle)
		x++

		u.s.SetContent(x, y, " ", style)
		x++
	}
}

func lineOptionLength(o []string) int {
	count := 0
	for _, i := range o {
		count += len(i)
	}
	return count + 4*len(o) // spacer and arrows <entry>
}

// Box the u.boxText onto the screen
func (u *UI) Box() {
	w, h := u.s.Size()

	// Find dimensions of text
	boxWidth := 10
	for _, s := range u.boxText {
		if len(s) > boxWidth && len(s) < w-4 {
			boxWidth = len(s)
		}
	}
	boxHeight := len(u.boxText)

	// position
	x := (w - boxWidth) / 2
	y := (h - boxHeight) / 2
	xmax := x + boxWidth
	if len(u.boxMenu) != 0 {
		count := lineOptionLength(u.boxMenu)
		xmax = max(x+boxWidth, x+count)
	}
	ymax := y + len(u.boxText)

	// draw text
	style := styleDefault.Background(colorRed).Reverse(true)
	for i, s := range u.boxText {
		u.Line(x, y+i, xmax, style, ' ', s)
		style = styleDefault.Reverse(true)
	}

	if len(u.boxMenu) != 0 {
		u.LineOptions(x, ymax, xmax, style, u.boxMenu, u.boxMenuButton)
		ymax++
	}

	// draw top border
	for i := y; i < ymax; i++ {
		u.s.SetContent(x-1, i, "│", style)
		u.s.SetContent(xmax, i, "│", style)
	}
	for j := x; j < xmax; j++ {
		u.s.SetContent(j, y-1, "─", style)
		u.s.SetContent(j, ymax, "─", style)
	}

	u.s.SetContent(x-1, y-1, "┌", style)
	u.s.SetContent(xmax, y-1, "┐", style)
	u.s.SetContent(x-1, ymax, "└", style)
	u.s.SetContent(xmax, ymax, "┘", style)
}

func (u *UI) moveBox(to int) {
	if len(u.boxMenu) == 0 {
		return
	}

	if to > 0 { // move right
		u.boxMenuButton++
	} else { // move left
		u.boxMenuButton--
	}

	if u.boxMenuButton >= len(u.boxMenu) {
		u.boxMenuButton = len(u.boxMenu) - 1
	} else if u.boxMenuButton < 0 {
		u.boxMenuButton = 0
	}
}

// find the biggest entry in the current listing
func (u *UI) biggestEntry() (biggest int64) {
	if u.d == nil {
		return
	}
	for i := range u.entries {
		attrs, _ := u.d.AttrI(u.sortPerm[i])
		if attrs.Size > biggest {
			biggest = attrs.Size
		}
	}
	return
}

// hasEmptyDir returns true if there is empty folder in current listing
func (u *UI) hasEmptyDir() bool {
	if u.d == nil {
		return false
	}
	for i := range u.entries {
		attrs, _ := u.d.AttrI(u.sortPerm[i])
		if attrs.IsDir && attrs.Count == 0 {
			return true
		}
	}
	return false
}

// Draw the current screen
func (u *UI) Draw() {
	ctx := context.Background()
	w, h := u.s.Size()
	u.dirListHeight = h - 3

	// Plot
	u.s.Clear()

	// Header line
	u.Linef(0, 0, w, styleDefault.Reverse(true), ' ', "rclone ncdu %s - use the arrow keys to navigate, press ? for help", fs.Version)

	// Directory line
	u.Linef(0, 1, w, styleDefault, '-', "-- %s ", u.path)

	// graphs
	const (
		graphBars = 10
		graph     = "##########          "
	)

	// Directory listing
	if u.d != nil {
		y := 2
		perBar := u.biggestEntry() / graphBars
		if perBar == 0 {
			perBar = 1
		}
		showEmptyDir := u.hasEmptyDir()
		dirPos := u.dirPosMap[u.path]
		// Check to see if a rescan has invalidated the position
		if dirPos.offset >= len(u.sortPerm) {
			delete(u.dirPosMap, u.path)
			dirPos.offset = 0
			dirPos.entry = 0
		}
		for i, j := range u.sortPerm[dirPos.offset:] {
			entry := u.entries[j]
			n := i + dirPos.offset
			if y >= h-1 {
				break
			}
			var attrs scan.Attrs
			var err error
			if u.showModTime {
				attrs, err = u.d.AttrWithModTimeI(ctx, u.sortPerm[n])
			} else {
				attrs, err = u.d.AttrI(u.sortPerm[n])
			}
			_, isSelected := u.selectedEntries[entry.String()]
			style := styleDefault
			if attrs.EntriesHaveErrors {
				style = style.Foreground(colorYellow)
			}
			if err != nil {
				style = style.Foreground(colorRed)
			}
			if isSelected {
				style = style.Foreground(colorLightYellow)
			}
			if n == dirPos.entry {
				style = style.Reverse(true)
			}
			mark := ' '
			if attrs.IsDir {
				mark = '/'
			}
			fileFlag := ' '
			message := ""
			if !attrs.Readable {
				message = " [not read yet]"
			}
			if attrs.CountUnknownSize > 0 {
				message = fmt.Sprintf(" [%d of %d files have unknown size, size may be underestimated]", attrs.CountUnknownSize, attrs.Count)
				fileFlag = '~'
			}
			if attrs.EntriesHaveErrors {
				message = " [some subdirectories could not be read, size may be underestimated]"
				fileFlag = '.'
			}
			if err != nil {
				message = fmt.Sprintf(" [%s]", err)
				fileFlag = '!'
			}
			extras := ""
			if u.showCounts {
				ss := operations.CountStringField(attrs.Count, u.humanReadable, 9) + " "
				if attrs.Count > 0 {
					extras += ss
				} else {
					extras += strings.Repeat(" ", len(ss))
				}
			}
			if u.showDirAverageSize {
				avg := attrs.AverageSize()
				ss := operations.SizeStringField(int64(avg), u.humanReadable, 9) + " "
				if avg > 0 {
					extras += ss
				} else {
					extras += strings.Repeat(" ", len(ss))
				}
			}
			if u.showModTime {
				extras += attrs.ModTime.Local().Format("2006-01-02 15:04:05") + " "
			}
			if showEmptyDir {
				if attrs.IsDir && attrs.Count == 0 && fileFlag == ' ' {
					fileFlag = 'e'
				}
			}
			if u.showGraph {
				bars := (attrs.Size + perBar/2 - 1) / perBar
				// clip if necessary - only happens during startup
				if bars > 10 {
					bars = 10
				} else if bars < 0 {
					bars = 0
				}
				extras += "[" + graph[graphBars-bars:2*graphBars-bars] + "] "
			}
			u.Linef(0, y, w, style, ' ', "%c %s %s%c%s%s",
				fileFlag, operations.SizeStringField(attrs.Size, u.humanReadable, 12), extras, mark, path.Base(entry.Remote()), message)
			y++
		}
	}

	// Footer
	if u.d == nil {
		u.Line(0, h-1, w, styleDefault.Reverse(true), ' ', "Waiting for root directory...")
	} else {
		message := ""
		if u.listing {
			message = " [listing in progress]"
		}
		size, count := u.d.Attr()
		u.Linef(0, h-1, w, styleDefault.Reverse(true), ' ', "Total usage: %s, Objects: %s%s",
			operations.SizeString(size, u.humanReadable), operations.CountString(count, u.humanReadable), message)
	}

	// Show the box on top if required
	if u.showBox {
		u.Box()
	}
}

// Move the cursor this many spaces adjusting the viewport as necessary
func (u *UI) move(d int) {
	if u.d == nil {
		return
	}

	absD := d
	if d < 0 {
		absD = -d
	}

	entries := len(u.entries)

	// Fetch current dirPos
	dirPos := u.dirPosMap[u.path]

	dirPos.entry += d

	// check entry in range
	if dirPos.entry < 0 {
		dirPos.entry = 0
	} else if dirPos.entry >= entries {
		dirPos.entry = entries - 1
	}

	// check cursor still on screen
	p := dirPos.entry - dirPos.offset // where dirPos.entry appears on the screen
	if p < 0 {
		dirPos.offset -= absD
	} else if p >= u.dirListHeight {
		dirPos.offset += absD
	}

	// check dirPos.offset in bounds
	if entries == 0 || dirPos.offset < 0 {
		dirPos.offset = 0
	} else if dirPos.offset >= entries {
		dirPos.offset = entries - 1
	}

	// toggle the current file for selection in selection mode
	if u.visualSelectMode {
		u.toggleSelectForCursor()
	}

	// write dirPos back for later
	u.dirPosMap[u.path] = dirPos
}

func (u *UI) removeEntry(pos int) {
	u.d.Remove(pos)
	u.setCurrentDir(u.d)
}

func (u *UI) delete() {
	if u.d == nil || len(u.entries) == 0 {
		return
	}
	if len(u.selectedEntries) > 0 {
		u.deleteSelected()
	} else {
		u.deleteSingle()
	}
}

// delete the entry at the current position
func (u *UI) deleteSingle() {
	ctx := context.Background()
	cursorPos := u.dirPosMap[u.path]
	dirPos := u.sortPerm[cursorPos.entry]
	dirEntry := u.entries[dirPos]
	u.boxMenu = []string{"cancel", "confirm"}
	if obj, isFile := dirEntry.(fs.Object); isFile {
		u.boxMenuHandler = func(f fs.Fs, p string, o int) (string, error) {
			if o != 1 {
				return "Aborted!", nil
			}
			err := operations.DeleteFile(ctx, obj)
			if err != nil {
				return "", err
			}
			u.removeEntry(dirPos)
			if cursorPos.entry >= len(u.entries) {
				u.move(-1) // move back onto a valid entry
			}
			return "Successfully deleted file!", nil
		}
		u.popupBox([]string{
			"Delete this file?",
			fspath.JoinRootPath(u.fsName, dirEntry.String())})
	} else {
		u.boxMenuHandler = func(f fs.Fs, p string, o int) (string, error) {
			if o != 1 {
				return "Aborted!", nil
			}
			err := operations.Purge(ctx, f, dirEntry.String())
			if err != nil {
				return "", err
			}
			u.removeEntry(dirPos)
			if cursorPos.entry >= len(u.entries) {
				u.move(-1) // move back onto a valid entry
			}
			return "Successfully purged folder!", nil
		}
		u.popupBox([]string{
			"Purge this directory?",
			"ALL files in it will be deleted",
			fspath.JoinRootPath(u.fsName, dirEntry.String())})
	}
}

// deletion is the deletion of the selected entries, one at a time
type deletion struct {
	f         fs.Fs
	keys      []string // selected entries left to delete
	current   string   // selected entry being deleted
	positions []int    // positions in u.entries of the deleted entries
	total     int
}

// deletedMsg is sent when one selected entry is deleted
type deletedMsg struct {
	err error
}

func (u *UI) deleteSelected() {
	u.boxMenu = []string{"cancel", "confirm"}

	u.boxMenuHandler = func(f fs.Fs, p string, o int) (string, error) {
		if o != 1 {
			return "Aborted!", nil
		}

		// the menu has been handled, so don't draw it over the progress
		u.boxMenu = []string{}

		u.deleting = &deletion{f: f, total: len(u.selectedEntries)}
		for key := range u.selectedEntries {
			u.deleting.keys = append(u.deleting.keys, key)
		}
		return "", nil
	}
	u.popupBox([]string{
		"Delete selected items?",
		fmt.Sprintf("ALL %d items will be deleted", len(u.selectedEntries))})
}

// deleteNext records the result of the last deletion and starts the
// next one. The progress shows between deletions.
func (u *UI) deleteNext(err error) tea.Cmd {
	del := u.deleting
	if err != nil {
		u.deleting = nil
		u.showResult("", err)
		return u.replayDeferred()
	}
	if del.current != "" {
		del.positions = append(del.positions, u.sortPerm[u.selectedEntries[del.current].entry])
		delete(u.selectedEntries, del.current)
	}
	if len(del.keys) == 0 {
		u.deleting = nil

		// deleting all entries at once, as doing it during the deletions
		// could cause issues.
		sort.Sort(sort.Reverse(sort.IntSlice(del.positions)))
		for _, dirPos := range del.positions {
			u.removeEntry(dirPos)
		}

		// move cursor at end if needed
		cursorPos := u.dirPosMap[u.path]
		if cursorPos.entry >= len(u.entries) {
			u.move(-1)
		}

		u.showResult(fmt.Sprintf("Successfully deleted %d items!", len(del.positions)), nil)
		return u.replayDeferred()
	}

	del.current, del.keys = del.keys[0], del.keys[1:]
	u.popupBox([]string{
		"Deleting selected items...",
		fmt.Sprintf("%d of %d", len(del.positions)+1, del.total)})
	dirEntry := u.entries[u.sortPerm[u.selectedEntries[del.current].entry]]
	f := del.f
	return func() tea.Msg {
		ctx := context.Background()
		if obj, isFile := dirEntry.(fs.Object); isFile {
			return deletedMsg{operations.DeleteFile(ctx, obj)}
		}
		return deletedMsg{operations.Purge(ctx, f, dirEntry.String())}
	}
}

// replayDeferred handles the messages that arrived while deleting
func (u *UI) replayDeferred() tea.Cmd {
	msgs := u.deferred
	u.deferred = nil
	cmds := make([]tea.Cmd, 0, len(msgs))
	for _, msg := range msgs {
		_, cmd := u.Update(msg)
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

func (u *UI) displayPath() {
	u.togglePopupBox([]string{
		"Current Path",
		u.path,
	})
}

func (u *UI) copyPath() {
	if !clipboard.Unsupported {
		_ = clipboard.WriteAll(u.path)
	}
}

// Sort by the configured sort method
type ncduSort struct {
	sortPerm []int
	entries  fs.DirEntries
	d        *scan.Dir
	u        *UI
}

// Less is part of sort.Interface.
func (ds *ncduSort) Less(i, j int) bool {
	var iAvgSize, jAvgSize float64
	var iattrs, jattrs scan.Attrs
	if ds.u.sortByModTime != 0 {
		ctx := context.Background()
		iattrs, _ = ds.d.AttrWithModTimeI(ctx, ds.sortPerm[i])
		jattrs, _ = ds.d.AttrWithModTimeI(ctx, ds.sortPerm[j])
	} else {
		iattrs, _ = ds.d.AttrI(ds.sortPerm[i])
		jattrs, _ = ds.d.AttrI(ds.sortPerm[j])
	}
	iname, jname := ds.entries[ds.sortPerm[i]].Remote(), ds.entries[ds.sortPerm[j]].Remote()
	if iattrs.Count > 0 {
		iAvgSize = iattrs.AverageSize()
	}
	if jattrs.Count > 0 {
		jAvgSize = jattrs.AverageSize()
	}

	switch {
	case ds.u.sortByName < 0:
		return iname > jname
	case ds.u.sortByName > 0:
		break
	case ds.u.sortBySize < 0:
		if iattrs.Size != jattrs.Size {
			return iattrs.Size < jattrs.Size
		}
	case ds.u.sortBySize > 0:
		if iattrs.Size != jattrs.Size {
			return iattrs.Size > jattrs.Size
		}
	case ds.u.sortByModTime < 0:
		if iattrs.ModTime != jattrs.ModTime {
			return iattrs.ModTime.Before(jattrs.ModTime)
		}
	case ds.u.sortByModTime > 0:
		if iattrs.ModTime != jattrs.ModTime {
			return iattrs.ModTime.After(jattrs.ModTime)
		}
	case ds.u.sortByCount < 0:
		if iattrs.Count != jattrs.Count {
			return iattrs.Count < jattrs.Count
		}
	case ds.u.sortByCount > 0:
		if iattrs.Count != jattrs.Count {
			return iattrs.Count > jattrs.Count
		}
	case ds.u.sortByAverageSize < 0:
		if iAvgSize != jAvgSize {
			return iAvgSize < jAvgSize
		}
		// if avgSize is equal, sort by size
		if iattrs.Size != jattrs.Size {
			return iattrs.Size < jattrs.Size
		}
	case ds.u.sortByAverageSize > 0:
		if iAvgSize != jAvgSize {
			return iAvgSize > jAvgSize
		}
		// if avgSize is equal, sort by size
		if iattrs.Size != jattrs.Size {
			return iattrs.Size > jattrs.Size
		}
	}
	// if everything equal, sort by name
	return iname < jname
}

// Swap is part of sort.Interface.
func (ds *ncduSort) Swap(i, j int) {
	ds.sortPerm[i], ds.sortPerm[j] = ds.sortPerm[j], ds.sortPerm[i]
}

// Len is part of sort.Interface.
func (ds *ncduSort) Len() int {
	return len(ds.sortPerm)
}

// sort the permutation map of the current directory
func (u *UI) sortCurrentDir() {
	u.sortPerm = u.sortPerm[:0]
	for i := range u.entries {
		u.sortPerm = append(u.sortPerm, i)
	}
	data := ncduSort{
		sortPerm: u.sortPerm,
		entries:  u.entries,
		d:        u.d,
		u:        u,
	}
	sort.Sort(&data)
	if len(u.invSortPerm) < len(u.sortPerm) {
		u.invSortPerm = make([]int, len(u.sortPerm))
	}
	for i, j := range u.sortPerm {
		u.invSortPerm[j] = i
	}
}

// setCurrentDir sets the current directory
func (u *UI) setCurrentDir(d *scan.Dir) {
	u.d = d
	u.entries = d.Entries()
	u.path = fspath.JoinRootPath(u.fsName, d.Path())
	u.selectedEntries = make(map[string]dirPos)
	u.visualSelectMode = false
	u.sortCurrentDir()
}

// enters the current entry
func (u *UI) enter() {
	if u.d == nil || len(u.entries) == 0 {
		return
	}
	dirPos := u.dirPosMap[u.path]
	d, _ := u.d.GetDir(u.sortPerm[dirPos.entry])
	if d == nil {
		return
	}
	u.setCurrentDir(d)
}

// handles a box option that was selected
func (u *UI) handleBoxOption() tea.Cmd {
	msg, err := u.boxMenuHandler(u.f, u.path, u.boxMenuButton)
	// reset
	u.boxMenuButton = 0
	u.boxMenu = []string{}
	u.boxMenuHandler = nil
	if u.deleting != nil {
		return u.deleteNext(nil)
	}
	u.showResult(msg, err)
	return nil
}

// showResult shows the result of a box option
func (u *UI) showResult(msg string, err error) {
	if err != nil {
		u.popupBox([]string{
			"error:",
			err.Error(),
		})
		return
	}

	u.popupBox([]string{"Finished:", msg})

}

// up goes up to the parent directory
func (u *UI) up() {
	if u.d == nil {
		return
	}
	parent := u.d.Parent()
	if parent != nil {
		u.setCurrentDir(parent)
	}
}

// popupBox shows a box with the text in
func (u *UI) popupBox(text []string) {
	u.boxText = text
	u.showBox = true
}

// togglePopupBox shows a box with the text in
func (u *UI) togglePopupBox(text []string) {
	if u.showBox && reflect.DeepEqual(u.boxText, text) {
		u.showBox = false
	} else {
		u.popupBox(text)
	}
}

// toggle the sorting for the flag passed in
func (u *UI) toggleSort(sortType *int8) {
	old := *sortType
	u.sortBySize = 0
	u.sortByCount = 0
	u.sortByName = 0
	u.sortByAverageSize = 0
	if old == 0 {
		*sortType = 1
	} else {
		*sortType = -old
	}
	u.sortCurrentDir()
}

func (u *UI) toggleSelectForCursor() {
	cursorPos := u.dirPosMap[u.path]
	dirPos := u.sortPerm[cursorPos.entry]
	dirEntry := u.entries[dirPos]

	_, present := u.selectedEntries[dirEntry.String()]

	if present {
		delete(u.selectedEntries, dirEntry.String())
	} else {
		u.selectedEntries[dirEntry.String()] = cursorPos
	}
}

// NewUI creates a new user interface for ncdu on f
func NewUI(f fs.Fs) *UI {
	return &UI{
		s:                  &screen{},
		f:                  f,
		path:               "Waiting for root...",
		dirListHeight:      20, // updated in Draw
		fsName:             fs.ConfigString(f),
		showGraph:          true,
		showCounts:         false,
		showDirAverageSize: false,
		humanReadable:      true,
		sortByName:         0,
		sortBySize:         1, // Sort by largest first
		sortByModTime:      0,
		sortByCount:        0,
		dirPosMap:          make(map[string]dirPos),
		selectedEntries:    make(map[string]dirPos),
	}
}

// scanMsg is a result from the scan numbered scan
type scanMsg struct {
	scan int
	root *scan.Dir // the root directory, if not nil
	done bool      // whether the scan has ended
	err  error     // error that ended the scan
}

// scan starts a new scan of the remote
func (u *UI) scan() tea.Cmd {
	if cancel := u.cancel; cancel != nil {
		cancel()
	}
	u.listing = true
	ctx := context.Background()
	ctx, u.cancel = context.WithCancel(ctx)
	u.scans++
	u.rootChan, u.errChan, u.updated = scan.Scan(ctx, u.f)
	return u.listen()
}

// listen waits for the next result from the current scan
func (u *UI) listen() tea.Cmd {
	n, rootChan, errChan, updated := u.scans, u.rootChan, u.errChan, u.updated
	return func() tea.Msg {
		select {
		case root := <-rootChan:
			return scanMsg{scan: n, root: root}
		case err := <-errChan:
			return scanMsg{scan: n, done: true, err: err}
		case <-updated:
			return scanMsg{scan: n}
		}
	}
}

// Init implements tea.Model. It starts the scan.
func (u *UI) Init() tea.Cmd {
	return u.scan()
}

// Update implements tea.Model
func (u *UI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// The deletion of the selected entries is in steps, so that the
	// progress shows. Other messages wait until it is done.
	switch msg := msg.(type) {
	case deletedMsg:
		return u, u.deleteNext(msg.err)
	case tea.WindowSizeMsg:
		u.s.resize(msg.Width, msg.Height)
		return u, nil
	}
	if u.deleting != nil {
		u.deferred = append(u.deferred, msg)
		return u, nil
	}

	switch msg := msg.(type) {
	case scanMsg:
		if msg.scan != u.scans {
			return u, nil
		}
		switch {
		case msg.root != nil:
			u.root = msg.root
			u.setCurrentDir(msg.root)
		case msg.done:
			if msg.err != nil {
				u.err = fmt.Errorf("ncdu directory listing: %w", msg.err)
				return u, tea.Quit
			}
			u.listing = false
		default:
			// TODO: might want to limit updates per second
			u.sortCurrentDir()
		}
		return u, u.listen()
	case tea.KeyPressMsg:
		return u, u.key(msg.String())
	}
	return u, nil
}

// key handles the key press k
func (u *UI) key(k string) tea.Cmd {
	switch k {
	case "esc", "ctrl+c", "q":
		if u.showBox || k == "esc" {
			u.showBox = false
			u.boxMenuButton = 0
			u.boxMenu = []string{}
			u.boxMenuHandler = nil
		} else {
			return tea.Quit
		}
	case "down", "j":
		u.move(1)
	case "up", "k":
		u.move(-1)
	case "pgdown", "-", "_":
		u.move(u.dirListHeight)
	case "pgup", "=", "+":
		u.move(-u.dirListHeight)
	case "left", "h":
		if u.showBox {
			u.moveBox(-1)
			break
		}
		u.up()
	case "enter":
		if len(u.boxMenu) > 0 {
			return u.handleBoxOption()
		}
		u.enter()
	case "right", "l":
		if u.showBox {
			u.moveBox(1)
			break
		}
		u.enter()
	case "c":
		u.showCounts = !u.showCounts
	case "m":
		u.showModTime = !u.showModTime
	case "g":
		u.showGraph = !u.showGraph
	case "a":
		u.showDirAverageSize = !u.showDirAverageSize
	case "n":
		u.toggleSort(&u.sortByName)
	case "s":
		u.toggleSort(&u.sortBySize)
	case "M":
		u.toggleSort(&u.sortByModTime)
	case "v":
		u.toggleSelectForCursor()
	case "V":
		u.visualSelectMode = !u.visualSelectMode
	case "C":
		u.toggleSort(&u.sortByCount)
	case "A":
		u.toggleSort(&u.sortByAverageSize)
	case "y":
		u.copyPath()
	case "Y":
		u.displayPath()
	case "d":
		u.delete()
	case "u":
		u.humanReadable = !u.humanReadable
	case "D":
		u.deleteSelected()
	case "?":
		u.togglePopupBox(helpText())
	case "r":
		// restart scan
		return u.scan()

	// Refresh the screen. Not obvious what key to map
	// this onto, but ^L is a common choice.
	case "ctrl+l":
		return tea.ClearScreen
	}
	return nil
}

// View implements tea.Model
func (u *UI) View() tea.View {
	if u.s.w > 0 && u.s.h > 0 {
		u.Draw()
	}
	v := tea.NewView(u.s.String())
	v.AltScreen = true
	return v
}

// Run shows the user interface
func (u *UI) Run() error {
	// Hijack log output so that it doesn't corrupt the screen.
	if !log.Redirected() {
		var logs []string
		log.Handler.SetOutput(func(level slog.Level, text string) {
			if len(logs) > 100 {
				logs = logs[len(logs)-100:]
			}
			logs = append(logs, text)
		})
		defer func() {
			log.Handler.ResetOutput()
			for _, text := range logs {
				_, _ = os.Stderr.WriteString(text)
			}
		}()
	}

	if _, err := tea.NewProgram(u).Run(); err != nil {
		return fmt.Errorf("ncdu: %w", err)
	}
	return u.err
}
