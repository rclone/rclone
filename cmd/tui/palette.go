//go:build !plan9 && !js && !aix

package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

// paletteCommand is an entry in the command palette
type paletteCommand struct {
	name    string
	desc    string
	binding *key.Binding
	run     func() tea.Cmd
}

func (a *app) commands() []paletteCommand {
	pressKey := func(b key.Binding) func() tea.Cmd {
		return func() tea.Cmd {
			return a.onKey(tea.KeyPressMsg(keyFor(b)))
		}
	}
	bound := func(name, desc string, b key.Binding) paletteCommand {
		return paletteCommand{name: name, desc: desc, binding: &b, run: pressKey(b)}
	}
	return []paletteCommand{
		bound("copy", "copy the selection to the other pane", keys.Copy),
		bound("move", "move the selection to the other pane", keys.Move),
		bound("sync", "make the other pane the same as this one (asks first)", keys.Sync),
		{name: "check", desc: "compare this pane with the other pane", run: a.check},
		bound("delete", "delete the selection (asks first)", keys.Delete),
		bound("rename", "rename the item under the cursor", keys.Rename),
		bound("mkdir", "make a new directory", keys.Mkdir),
		{name: "rmdirs", desc: "remove empty directories here", run: func() tea.Cmd {
			return a.simpleJob("Remove empty directories", "Remove all empty directories inside "+a.panes[a.active].loc.String()+"?", "rmdirs",
				removeEmptyDirs)
		}},
		{name: "cleanup", desc: "empty the trash or remove old versions", run: func() tea.Cmd {
			return a.simpleJob("Clean up", "Empty the trash or delete old versions on "+a.panes[a.active].loc.String()+"? Not all remotes support this.", "cleanup",
				cleanUp)
		}},
		{name: "link", desc: "make a public link to the item under the cursor", run: a.link},
		bound("info", "show details of the item under the cursor", keys.Info),
		{name: "about", desc: "show the quota and usage of this remote", run: func() tea.Cmd {
			p := a.panes[a.active]
			if p.loc.isRemotes() {
				return nil
			}
			loc := p.loc
			d := newTextDialog("About "+loc.root, nil)
			a.pushOverlay(d)
			return loadText(d, func() ([]string, error) { return about(a.ctx, loc) })
		}},
		{name: "size", desc: "explore disk usage here with rclone ncdu", run: a.diskUsage},
		bound("view", "show the start of a text file", keys.View),
		bound("filter", "filter this pane by name", keys.Filter),
		bound("find", "find names in this directory and below", keys.Find),
		bound("sort", "change the sort order", keys.Sort),
		bound("goto", "go to a remote:path or local path", keys.GoTo),
		bound("refresh", "list this directory again", keys.Refresh),
		bound("zoom", "show only this pane", keys.Zoom),
		bound("copy path", "copy the path under the cursor to the clipboard", keys.Yank),
		{name: "remotes", desc: "show the list of remotes in this pane", run: func() tea.Cmd { return a.navigate(a.active, remotesLocation) }},
		{name: "new remote", desc: "set up a new remote", run: a.newRemote},
		{name: "serve", desc: "serve this directory over http, webdav, sftp, …", run: a.serve},
		{name: "mount", desc: "mount this directory as a local disk", run: a.mount},
		{name: "services", desc: "list and stop running serves and mounts", run: a.servicesDialog},
		{name: "dry run", desc: "turn dry run on or off for new jobs", run: a.toggleDryRun},
		{name: "bwlimit", desc: "limit the transfer speed", run: a.setBwLimit},
		bound("jobs", "show the running and finished jobs", keys.Jobs),
		bound("log", "show the log", keys.Logs),
		bound("help", "show all keys", keys.Help),
		bound("quit", "quit rclone tui", keys.Quit),
	}
}

// keyFor makes a key press that matches b
func keyFor(b key.Binding) tea.Key {
	k := b.Keys()[0]
	switch k {
	case "space":
		return tea.Key{Code: tea.KeySpace, Text: " "}
	case "enter":
		return tea.Key{Code: tea.KeyEnter}
	case "esc":
		return tea.Key{Code: tea.KeyEscape}
	}
	r := []rune(k)
	return tea.Key{Code: r[0], Text: k}
}

func (a *app) palette() overlay {
	var items []pickItem
	for _, c := range a.commands() {
		hint := ""
		if c.binding != nil {
			hint = c.binding.Help().Key
		}
		items = append(items, pickItem{label: c.name, detail: c.desc, hint: hint, run: c.run})
	}
	return &pickerDialog{title: "Commands", list: newPickList(items, "")}
}

func newHelpDialog() *textDialog {
	var lines []string
	for i, g := range helpGroups() {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, styleTitle.Render(g.title))
		for _, b := range g.bindings {
			h := b.Help()
			lines = append(lines, fmt.Sprintf("  %s %s", styleKey.Render(fit(h.Key, 12)), h.Desc))
		}
	}
	lines = append(lines, "",
		styleTitle.Render("Tips"),
		"  Actions work on the marked items, or on the item under the cursor.",
		"  Copy, move and sync go from the active pane to the other pane.",
		"  Jobs run in the background. Press w to see them or cancel them.",
		"  Press : to find any command by name, or F9 for the menus.",
		"  Alt and the bold letter of a menu title opens that menu.",
		"  The number keys 1 to 9 and 0 work as F1 to F10.",
		"  The filter (/) takes text, a glob such as *.jpg, ~regex, and ! to invert.",
		"  Find (f) takes the same, and looks in every directory below this one.",
		"  In go to (o), tab completes remote and directory names.",
		"  In the remote setup, ctrl+g makes a password and ctrl+x clears a value.",
		"  "+strings.TrimSpace(styleDim.Render("Global flags such as --transfers, --filter and --dry-run apply to every job.")),
	)
	d := newTextDialog("Keys", lines)
	return d
}
