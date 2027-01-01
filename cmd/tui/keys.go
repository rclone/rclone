//go:build !plan9 && !js && !aix

package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
)

// keyMap holds every key binding. The help overlay, the hint line,
// the command palette and the command docs are made from it.
type keyMap struct {
	Up, Down, PageUp, PageDown, Top, Bottom key.Binding
	Open, Parent, SwitchPane, GoTo          key.Binding

	Mark, Visual, Invert, MarkAll key.Binding

	Copy, Move, Rename, Mkdir, Delete, Sync key.Binding
	Info, View, Yank, Filter, Find, Sort    key.Binding
	Zoom                                    key.Binding
	Refresh                                 key.Binding

	NewRemote, EditRemote key.Binding

	Jobs, Logs, Palette, Menu, Help, Quit, Cancel key.Binding
}

var keys = keyMap{
	Up:         key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
	Down:       key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
	PageUp:     key.NewBinding(key.WithKeys("pgup", "ctrl+b"), key.WithHelp("pgup", "page up")),
	PageDown:   key.NewBinding(key.WithKeys("pgdown", "ctrl+f"), key.WithHelp("pgdn", "page down")),
	Top:        key.NewBinding(key.WithKeys("home", "g"), key.WithHelp("g/home", "first item")),
	Bottom:     key.NewBinding(key.WithKeys("end", "G"), key.WithHelp("G/end", "last item")),
	Open:       key.NewBinding(key.WithKeys("enter", "right", "l"), key.WithHelp("enter/→/l", "open")),
	Parent:     key.NewBinding(key.WithKeys("left", "h", "backspace"), key.WithHelp("←/h", "parent directory")),
	SwitchPane: key.NewBinding(key.WithKeys("tab", "shift+tab"), key.WithHelp("tab", "switch pane")),
	GoTo:       key.NewBinding(key.WithKeys("o"), key.WithHelp("o", "go to a path")),

	Mark:    key.NewBinding(key.WithKeys("space", "insert"), key.WithHelp("space", "mark")),
	Visual:  key.NewBinding(key.WithKeys("V"), key.WithHelp("V", "mark a range")),
	Invert:  key.NewBinding(key.WithKeys("*"), key.WithHelp("*", "invert marks")),
	MarkAll: key.NewBinding(key.WithKeys("ctrl+a"), key.WithHelp("ctrl+a", "mark all")),

	Copy:    key.NewBinding(key.WithKeys("c", "f5"), key.WithHelp("c/F5", "copy")),
	Move:    key.NewBinding(key.WithKeys("m", "f6"), key.WithHelp("m/F6", "move")),
	Rename:  key.NewBinding(key.WithKeys("r", "f2"), key.WithHelp("r/F2", "rename")),
	Mkdir:   key.NewBinding(key.WithKeys("n", "f7"), key.WithHelp("n/F7", "new directory")),
	Delete:  key.NewBinding(key.WithKeys("d", "f8", "delete"), key.WithHelp("d/F8", "delete")),
	Sync:    key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "sync")),
	Info:    key.NewBinding(key.WithKeys("i", "f4"), key.WithHelp("i/F4", "info")),
	View:    key.NewBinding(key.WithKeys("v", "f3"), key.WithHelp("v/F3", "view file")),
	Yank:    key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "copy path")),
	Filter:  key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	Find:    key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "find below")),
	Sort:    key.NewBinding(key.WithKeys("S"), key.WithHelp("S", "sort")),
	Zoom:    key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "zoom pane")),
	Refresh: key.NewBinding(key.WithKeys("R", "ctrl+r"), key.WithHelp("R", "refresh")),

	NewRemote:  key.NewBinding(key.WithKeys("n", "f7"), key.WithHelp("n/F7", "new remote")),
	EditRemote: key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit remote")),

	Jobs:    key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "jobs")),
	Logs:    key.NewBinding(key.WithKeys("L"), key.WithHelp("L", "log")),
	Palette: key.NewBinding(key.WithKeys(":", "ctrl+p"), key.WithHelp(":", "commands")),
	Menu:    key.NewBinding(key.WithKeys("f9"), key.WithHelp("F9", "menu")),
	Help:    key.NewBinding(key.WithKeys("?", "f1"), key.WithHelp("?", "help")),
	Quit:    key.NewBinding(key.WithKeys("q", "f10", "ctrl+c"), key.WithHelp("q", "quit")),
	Cancel:  key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
}

// helpGroup is a titled group of bindings for the help overlay
type helpGroup struct {
	title    string
	bindings []key.Binding
}

func helpGroups() []helpGroup {
	return []helpGroup{
		{"Move around", []key.Binding{keys.Up, keys.Down, keys.PageUp, keys.PageDown, keys.Top, keys.Bottom, keys.Open, keys.Parent, keys.SwitchPane, keys.GoTo, keys.Zoom, keys.Refresh}},
		{"Select", []key.Binding{keys.Mark, keys.Visual, keys.Invert, keys.MarkAll, keys.Filter, keys.Find, keys.Sort}},
		{"Act on the other pane", []key.Binding{keys.Copy, keys.Move, keys.Sync}},
		{"Act here", []key.Binding{keys.Rename, keys.Mkdir, keys.Delete, keys.Info, keys.View, keys.Yank}},
		{"In the remotes list", []key.Binding{keys.NewRemote, keys.EditRemote, keys.Rename, keys.Delete, keys.Info}},
		{"Windows", []key.Binding{keys.Menu, keys.Jobs, keys.Logs, keys.Palette, keys.Help, keys.Cancel, keys.Quit}},
	}
}

// helpText returns the key bindings as plain text for the docs
func helpText() string {
	var sb strings.Builder
	for i, g := range helpGroups() {
		if i > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%s:\n", g.title)
		for _, b := range g.bindings {
			h := b.Help()
			fmt.Fprintf(&sb, "  %-12s %s\n", h.Key, h.Desc)
		}
	}
	return sb.String()
}
