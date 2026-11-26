//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	"github.com/rclone/rclone/cmd/ncdu"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
)

var errReadOnly = errors.New("rclone tui was started with --read-only")

// quote quotes s for a POSIX shell if needed
func quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// command makes an rclone command line
func command(args ...string) string {
	parts := []string{"rclone"}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--") {
			parts = append(parts, arg)
		} else {
			parts = append(parts, quote(arg))
		}
	}
	if fs.GetConfig(context.Background()).DryRun {
		parts = append(parts, "--dry-run")
	}
	return strings.Join(parts, " ")
}

// commandLines returns at most n lines of commands for a dialog
func commandLines(cmds []string, n int) []string {
	out := []string{"", styleDim.Render("Same as:")}
	for i, c := range cmds {
		if i == n {
			out = append(out, styleDim.Render(fmt.Sprintf("  … and %d more", len(cmds)-n)))
			break
		}
		out = append(out, styleDim.Render("  "+c))
	}
	return out
}

// checkWritable returns an error if changes are not allowed
func (a *app) checkWritable() bool {
	if a.readOnly {
		a.setError(errReadOnly)
		return false
	}
	return true
}

// panesForTransfer returns the source and destination panes
func (a *app) panesForTransfer() (src, dst *pane, ok bool) {
	src, dst = a.panes[a.active], a.panes[1-a.active]
	if src.loc.isRemotes() || dst.loc.isRemotes() {
		a.setError(errors.New("open a directory in both panes first"))
		return nil, nil, false
	}
	if src.loc.search != "" || dst.loc.search != "" {
		a.setError(errors.New("this works on whole directories, so leave the search results first"))
		return nil, nil, false
	}
	return src, dst, true
}

// find asks for a name and shows the items in this directory and below
// that match it
func (a *app) find() tea.Cmd {
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		a.setError(errors.New("open a directory first"))
		return nil
	}
	dir := location{root: p.loc.root, dir: p.loc.dir}
	i := a.active
	a.pushOverlay(newInputDialog("Find", []string{
		"Find names in " + dir.String() + " and every directory below it.",
		"Text matches part of a name, *.jpg is a glob, ~ starts a regular expression and ! finds the names that do not match.",
	}, p.loc.search, func(s string) (tea.Cmd, error) {
		if s == "" {
			return nil, errors.New("type a name to find")
		}
		if _, err := compileFilter(s); err != nil {
			return nil, err
		}
		dir.search = s
		return a.navigate(i, dir), nil
	}))
	return nil
}

// transfer opens the copy dialog for the selection. The destination
// starts as the directory of the other pane.
func (a *app) transfer(move bool) tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	src, dst := a.panes[a.active], a.panes[1-a.active]
	if src.loc.isRemotes() {
		a.setError(errors.New("open a directory first"))
		return nil
	}
	items := src.selection()
	if len(items) == 0 {
		a.setError(errors.New("nothing selected"))
		return nil
	}
	dstLoc := dst.loc
	if dstLoc.isRemotes() {
		dstLoc = src.loc
	}
	a.pushOverlay(newCopyDialog(a, src.loc, dstLoc, items, move))
	return nil
}

// deleteSelection deletes the selection after asking
func (a *app) deleteSelection() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	p := a.panes[a.active]
	items := p.selection()
	if len(items) == 0 {
		return nil
	}
	var cmds []string
	dirs := 0
	for _, it := range items {
		target := p.loc.child(it.name).String()
		if it.isDir {
			dirs++
			cmds = append(cmds, command("purge", target))
		} else {
			cmds = append(cmds, command("deletefile", target))
		}
	}
	what := quote(items[0].name)
	if len(items) > 1 {
		what = plural(len(items), "item")
	}
	lines := []string{
		fmt.Sprintf("Delete %s (%s)?", what, summary(items)),
		pathLine(a, "from  ", p.loc.String()),
		"",
	}
	if dirs > 0 {
		lines = append(lines, styleError.Render("Directories are deleted with everything inside them."))
	}
	lines = append(lines, "This can't be undone.")
	loc := p.loc
	a.pushOverlay(&confirmDialog{
		title:   "Delete",
		lines:   append(lines, commandLines(cmds, 3)...),
		yesText: "Delete",
		danger:  true,
		onYes: func() tea.Cmd {
			p.marks = map[string]bool{}
			return a.startJob(jobSpec{
				title:   "delete " + what + " in " + loc.String(),
				cmds:    cmds,
				touches: []location{loc},
				run: func(ctx context.Context) error {
					return deleteItems(ctx, loc, items)
				},
			})
		},
	})
	return nil
}

func validName(name string) error {
	switch {
	case name == "":
		return errors.New("the name can't be empty")
	case name == "." || name == "..":
		return errors.New("that name is not allowed")
	}
	return nil
}

func (a *app) mkdir() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		return nil
	}
	loc := p.loc
	a.pushOverlay(newInputDialog("New directory", []string{"Make a directory in " + loc.String()}, "",
		func(name string) (tea.Cmd, error) {
			if err := validName(name); err != nil {
				return nil, err
			}
			noEmptyDirs := false
			return a.startJob(jobSpec{
				title:   "make directory " + name,
				cmds:    []string{command("mkdir", loc.child(name).String())},
				touches: []location{loc},
				run: func(ctx context.Context) error {
					if f, err := fsFor(ctx, loc); err == nil {
						noEmptyDirs = !f.Features().CanHaveEmptyDirectories
					}
					return makeDir(ctx, loc, name)
				},
				done: func(j *job) tea.Cmd {
					if j.err == nil && noEmptyDirs {
						a.setStatus(styleWarn.Render("Note: ") + "this remote can't keep empty directories, so " + name + " shows once it has files in it")
					}
					if j.err == nil && p.loc == loc {
						p.focusNext = name
					}
					return nil
				},
			}), nil
		}))
	return nil
}

func (a *app) rename() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	p := a.panes[a.active]
	e := p.current()
	if e == nil {
		return nil
	}
	item, loc := *e, p.loc
	a.pushOverlay(newInputDialog("Rename", []string{"New name for " + quote(item.name) + ". Use / to move it into a subdirectory."}, item.name,
		func(name string) (tea.Cmd, error) {
			if err := validName(name); err != nil {
				return nil, err
			}
			if name == item.name {
				return nil, nil
			}
			return a.startJob(jobSpec{
				title:   fmt.Sprintf("rename %s → %s", item.name, name),
				cmds:    []string{command("moveto", loc.child(item.name).String(), loc.child(name).String())},
				touches: []location{loc},
				run: func(ctx context.Context) error {
					return renameItem(ctx, loc, item, name)
				},
				done: func(j *job) tea.Cmd {
					if j.err == nil && p.loc == loc {
						p.focusNext = name
					}
					return nil
				},
			}), nil
		}))
	return nil
}

// sync makes the other pane the same as this one. It shows a dry run first.
func (a *app) sync() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	src, dst, ok := a.panesForTransfer()
	if !ok {
		return nil
	}
	if src.loc.contains(dst.loc) || dst.loc.contains(src.loc) {
		a.setError(errors.New("can't sync a directory with a directory inside it"))
		return nil
	}
	srcLoc, dstLoc := src.loc, dst.loc
	cmd := command("sync", "--create-empty-src-dirs", srcLoc.String(), dstLoc.String())
	plan := &syncPlan{}
	return a.startJob(jobSpec{
		title: "sync preview for " + dstLoc.String(),
		quiet: true,
		cmds:  []string{cmd + " --dry-run"},
		run: func(ctx context.Context) error {
			return syncDirs(ctx, srcLoc, dstLoc, plan)
		},
		done: func(j *job) tea.Cmd {
			if j.err != nil {
				return nil
			}
			a.confirmSync(srcLoc, dstLoc, plan, cmd)
			return nil
		},
	})
}

func (a *app) confirmSync(src, dst location, plan *syncPlan, cmd string) {
	if plan.empty() {
		a.setStatus(styleOK.Render("Already in sync: ") + dst.String() + " is the same as " + src.String())
		return
	}
	lines := []string{
		"Make the destination the same as the source?",
		pathLine(a, "source       ", src.String()),
		pathLine(a, "destination  ", dst.String()),
		"",
		fmt.Sprintf("  copy    %s (%s)", plural(plan.copies, "new file"), sizeText(plan.copyBytes)),
		fmt.Sprintf("  update  %s (%s)", plural(plan.updates, "file"), sizeText(plan.updateBytes)),
		fmt.Sprintf("  delete  %s (%s)", plural(len(plan.deletes), "file"), sizeText(plan.deleteBytes)),
	}
	if plan.errors > 0 {
		lines = append(lines, styleError.Render(fmt.Sprintf("  %s while checking, see the log (L)", plural(plan.errors, "error"))))
	}
	if len(plan.deletes) > 0 {
		lines = append(lines, "", styleError.Render("These files are deleted from the destination:"))
		for i, d := range plan.deletes {
			if i == 8 {
				lines = append(lines, fmt.Sprintf("  … and %d more", len(plan.deletes)-8))
				break
			}
			lines = append(lines, "  "+d)
		}
	}
	a.pushOverlay(&confirmDialog{
		title:   "Sync",
		lines:   append(lines, commandLines([]string{cmd}, 1)...),
		yesText: "Sync",
		danger:  len(plan.deletes) > 0,
		onYes: func() tea.Cmd {
			return a.startJob(jobSpec{
				title:   "sync " + src.String() + " → " + dst.String(),
				cmds:    []string{cmd},
				touches: []location{dst},
				run: func(ctx context.Context) error {
					return syncDirs(ctx, src, dst, nil)
				},
			})
		},
	})
}

// check compares the two panes
func (a *app) check() tea.Cmd {
	src, dst, ok := a.panesForTransfer()
	if !ok {
		return nil
	}
	srcLoc, dstLoc := src.loc, dst.loc
	res := &checkResult{}
	return a.startJob(jobSpec{
		title: "check " + srcLoc.String() + " against " + dstLoc.String(),
		cmds:  []string{command("check", srcLoc.String(), dstLoc.String())},
		run: func(ctx context.Context) error {
			err := checkDirs(ctx, srcLoc, dstLoc, res)
			// Differences are shown in the result, not as an error
			if err != nil && res.differ.Len()+res.missingOnDst.Len()+res.missingOnSrc.Len() > 0 && res.errs.Len() == 0 {
				return nil
			}
			return err
		},
		done: func(j *job) tea.Cmd {
			if j.cancelled {
				return nil
			}
			section := func(title, text string) []string {
				if text == "" {
					return []string{styleOK.Render("✓ ") + title + ": none"}
				}
				names := strings.Split(strings.TrimSpace(text), "\n")
				out := []string{styleWarn.Render("! ") + title + fmt.Sprintf(": %d", len(names))}
				for _, n := range names {
					out = append(out, "    "+n)
				}
				return out
			}
			lines := []string{"Compared " + srcLoc.String(), "with     " + dstLoc.String(), ""}
			lines = append(lines, section("Files that differ", res.differ.String())...)
			lines = append(lines, section("Only in "+srcLoc.String(), res.missingOnDst.String())...)
			lines = append(lines, section("Only in "+dstLoc.String(), res.missingOnSrc.String())...)
			if res.errs.Len() > 0 {
				lines = append(lines, section("Errors", res.errs.String())...)
			}
			a.pushOverlay(newTextDialog("Check result", lines))
			return nil
		},
	})
}

// loadText fills d in the background
func loadText(d *textDialog, fn func() ([]string, error)) tea.Cmd {
	d.loading = true
	return func() tea.Msg {
		lines, err := fn()
		return textMsg{target: d, lines: lines, err: err}
	}
}

func (a *app) info() tea.Cmd {
	p := a.panes[a.active]
	e := p.current()
	loc := p.loc
	if loc.isRemotes() && e == nil {
		return nil
	}
	var item *entry
	title := "Info: " + loc.String()
	if e != nil {
		c := *e
		item = &c
		title = "Info: " + e.name
	}
	ctx, cancel := context.WithCancel(a.ctx)
	d := newTextDialog(title, nil)
	d.onClose = cancel
	a.pushOverlay(d)
	return loadText(d, func() ([]string, error) {
		return infoLines(ctx, loc, item)
	})
}

func (a *app) preview() tea.Cmd {
	p := a.panes[a.active]
	e := p.current()
	if e == nil || e.isDir {
		return nil
	}
	item := *e
	ctx, cancel := context.WithCancel(a.ctx)
	d := newTextDialog(item.name, nil)
	d.wide = true
	d.onClose = cancel
	a.pushOverlay(d)
	return loadText(d, func() ([]string, error) {
		text, err := readPreview(ctx, item)
		if err != nil {
			return nil, err
		}
		return strings.Split(text, "\n"), nil
	})
}

// yank copies the path under the cursor to the clipboard
func (a *app) yank() tea.Cmd {
	p := a.panes[a.active]
	target := p.loc
	if e := p.current(); e != nil {
		if e.remoteType != "" {
			target = e.target
		} else {
			target = p.loc.child(e.name)
		}
	}
	s := target.String()
	if err := clipboard.WriteAll(s); err != nil {
		a.setStatus("Path: " + s + styleDim.Render(" (clipboard not available)"))
		return nil
	}
	a.setStatus("Copied " + s)
	return nil
}

func (a *app) link() tea.Cmd {
	p := a.panes[a.active]
	e := p.current()
	if e == nil || p.loc.isRemotes() {
		return nil
	}
	item, loc := *e, p.loc
	d := newTextDialog("Public link: "+item.name, nil)
	a.pushOverlay(d)
	return loadText(d, func() ([]string, error) {
		url, err := publicLink(a.ctx, loc, item)
		if err != nil {
			return nil, err
		}
		lines := []string{url}
		if clipboard.WriteAll(url) == nil {
			lines = append(lines, "", styleDim.Render("The link is on the clipboard."))
		}
		return lines, nil
	})
}

// simpleJob asks first and then runs fn on the current directory
func (a *app) simpleJob(title, question, cmdName string, fn func(ctx context.Context, loc location) error) tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		return nil
	}
	loc := p.loc
	cmd := command(cmdName, loc.String())
	a.pushOverlay(&confirmDialog{
		title:   title,
		lines:   append([]string{question}, commandLines([]string{cmd}, 1)...),
		yesText: title,
		danger:  true,
		onYes: func() tea.Cmd {
			return a.startJob(jobSpec{
				title:   strings.ToLower(title) + " " + loc.String(),
				cmds:    []string{cmd},
				touches: []location{loc},
				run: func(ctx context.Context) error {
					return fn(ctx, loc)
				},
			})
		},
	})
	return nil
}

func (a *app) goTo() tea.Cmd {
	p := a.panes[a.active]
	value := ""
	if !p.loc.isRemotes() {
		value = p.loc.String()
	}
	i := a.active
	d := newInputDialog("Go to", []string{"Type a remote:path or a local path. Tab completes remote and directory names."}, value,
		func(s string) (tea.Cmd, error) {
			if s == "" {
				return a.navigate(i, remotesLocation), nil
			}
			loc, err := parseLocation(s)
			if err != nil {
				return nil, err
			}
			return a.navigate(i, loc), nil
		})
	ctx := a.ctx
	d.complete = func(value string) tea.Cmd {
		return func() tea.Msg {
			v, options := completePath(ctx, value)
			return completionMsg{target: d, value: v, options: options}
		}
	}
	a.pushOverlay(d)
	return nil
}

func (a *app) sortMenu() tea.Cmd {
	p := a.panes[a.active]
	var items []pickItem
	for _, k := range []sortKey{sortName, sortSize, sortTime} {
		k := k
		label := "by " + k.String()
		if k == p.sortBy {
			label += styleDim.Render(" (current, choose again to reverse)")
		}
		items = append(items, pickItem{label: label, value: k.String(), run: func() tea.Cmd {
			if p.sortBy == k {
				p.reverse = !p.reverse
			} else {
				p.sortBy, p.reverse = k, false
			}
			name := ""
			if e := p.current(); e != nil {
				name = e.name
			}
			p.applySortFilter(name)
			return nil
		}})
	}
	a.pushOverlay(&pickerDialog{title: "Sort", list: newPickList(items, p.sortBy.String())})
	return nil
}

func (a *app) toggleDryRun() tea.Cmd {
	ci := fs.GetConfig(a.ctx)
	ci.DryRun = !ci.DryRun
	if ci.DryRun {
		a.setStatus("Dry run is on: nothing is changed")
	} else {
		a.setStatus("Dry run is off")
	}
	return nil
}

func (a *app) setBwLimit() tea.Cmd {
	a.pushOverlay(newInputDialog("Bandwidth limit", []string{
		"Limit the transfer speed, for example 10M for 10 MiB/s, or off.",
		"It applies to all the running jobs straight away.",
	}, a.bwlimit, func(s string) (tea.Cmd, error) {
		if s == "" {
			s = "off"
		}
		if _, err := callRc(a.ctx, "core/bwlimit", rc.Params{"rate": s}); err != nil {
			return nil, err
		}
		a.bwlimit = s
		if s == "off" {
			a.bwlimit = ""
		}
		a.setStatus("Bandwidth limit: " + s)
		return nil, nil
	}))
	return nil
}

// ncduCommand runs rclone ncdu while the TUI is paused
type ncduCommand struct {
	loc location
	ctx context.Context
}

func (c *ncduCommand) Run() error {
	f, err := fsAt(c.ctx, c.loc)
	if err != nil {
		return err
	}
	return ncdu.NewUI(f).Run()
}

func (c *ncduCommand) SetStdin(io.Reader)  {}
func (c *ncduCommand) SetStdout(io.Writer) {}
func (c *ncduCommand) SetStderr(io.Writer) {}

// ncduDoneMsg is sent when ncdu exits
type ncduDoneMsg struct {
	loc location
	err error
}

func (a *app) diskUsage() tea.Cmd {
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		return nil
	}
	loc := p.loc
	return tea.Exec(&ncduCommand{loc: loc, ctx: a.ctx}, func(err error) tea.Msg {
		return ncduDoneMsg{loc: loc, err: err}
	})
}

// serveTypes are the protocols offered for serve
var serveTypes = []string{"http", "webdav", "ftp", "sftp", "s3", "dlna", "nfs", "restic"}

// service is a running serve or mount
type service struct {
	kind string
	id   string
	loc  location
	addr string
}

func (a *app) serve() tea.Cmd {
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		a.setError(errors.New("open a directory to serve first"))
		return nil
	}
	loc := p.loc
	var items []pickItem
	for _, t := range serveTypes {
		t := t
		items = append(items, pickItem{label: t, run: func() tea.Cmd {
			a.pushOverlay(newInputDialog("Serve "+t, []string{
				"Serve " + loc.String() + " over " + t + ".",
				"Address to listen on, for example localhost:8080.",
			}, "localhost:8080", func(addr string) (tea.Cmd, error) {
				out, err := callRc(a.ctx, "serve/start", rc.Params{"type": t, "fs": loc.String(), "addr": addr})
				if err != nil {
					return nil, err
				}
				id, _ := out["id"].(string)
				got, _ := out["addr"].(string)
				a.services = append(a.services, &service{kind: "serve " + t, id: id, loc: loc, addr: got})
				a.setStatus(fmt.Sprintf("Serving %s over %s on %s (stop it from the services list)", loc, t, got))
				return nil, nil
			}))
			return nil
		}})
	}
	a.pushOverlay(&pickerDialog{title: "Serve " + loc.String(), list: newPickList(items, "")})
	return nil
}

func (a *app) mount() tea.Cmd {
	p := a.panes[a.active]
	if p.loc.isRemotes() {
		a.setError(errors.New("open a directory to mount first"))
		return nil
	}
	loc := p.loc
	a.pushOverlay(newInputDialog("Mount "+loc.String(), []string{
		"Local directory to mount " + loc.String() + " on.",
		"This needs FUSE (or WinFsp on Windows).",
	}, "", func(dir string) (tea.Cmd, error) {
		if dir == "" {
			return nil, errors.New("type a directory")
		}
		_, err := callRc(a.ctx, "mount/mount", rc.Params{"fs": loc.String(), "mountPoint": dir})
		if err != nil {
			return nil, err
		}
		a.services = append(a.services, &service{kind: "mount", id: dir, loc: loc, addr: dir})
		a.setStatus("Mounted " + loc.String() + " on " + dir)
		return nil, nil
	}))
	return nil
}

func (a *app) stopService(s *service) error {
	var err error
	if s.kind == "mount" {
		_, err = callRc(a.ctx, "mount/unmount", rc.Params{"mountPoint": s.id})
	} else {
		_, err = callRc(a.ctx, "serve/stop", rc.Params{"id": s.id})
	}
	if err != nil {
		return err
	}
	for i := range a.services {
		if a.services[i] == s {
			a.services = append(a.services[:i], a.services[i+1:]...)
			break
		}
	}
	return nil
}

func (a *app) servicesDialog() tea.Cmd {
	var items []pickItem
	for _, s := range a.services {
		s := s
		items = append(items, pickItem{label: s.kind + " " + s.loc.String(), detail: s.addr, hint: "enter stops", run: func() tea.Cmd {
			if err := a.stopService(s); err != nil {
				a.setError(err)
			} else {
				a.setStatus("Stopped " + s.kind + " " + s.loc.String())
			}
			return nil
		}})
	}
	lines := []string{"Choose a service to stop it."}
	if len(items) == 0 {
		lines = []string{"Nothing is served or mounted. Use the serve and mount commands in the palette (:)."}
	}
	a.pushOverlay(&pickerDialog{title: "Services", lines: lines, list: newPickList(items, "")})
	return nil
}

func (a *app) stopAllServices() {
	for _, s := range append([]*service(nil), a.services...) {
		if err := a.stopService(s); err != nil {
			fs.Errorf(nil, "Failed to stop %s %s: %v", s.kind, s.loc, err)
		}
	}
}
