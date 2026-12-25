//go:build !plan9 && !js && !aix

package tui

import (
	"strings"
	"unicode"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/rclone/rclone/fs"
)

// menuItem refers to a command of the palette by name. An empty name
// is a separator.
type menuItem struct {
	name, label string
}

// menuDef is one menu of the menu bar. Items of a pane menu act on that pane.
type menuDef struct {
	title string
	pane  int // 0 or 1 for a pane menu, -1 otherwise
	items []menuItem
}

var separator = menuItem{}

func menuDefs() []menuDef {
	paneItems := []menuItem{
		{"sort", "Sort…"}, {"filter", "Filter…"}, {"find", "Find…"}, {"refresh", "Refresh"}, separator,
		{"goto", "Go to…"}, {"remotes", "Remotes list"}, {"zoom", "Zoom pane"},
	}
	return []menuDef{
		{"Left", 0, paneItems},
		{"File", -1, []menuItem{
			{"view", "View"}, {"info", "Info"}, {"rename", "Rename…"}, {"mkdir", "New directory…"}, separator,
			{"copy", "Copy…"}, {"move", "Move…"}, {"delete", "Delete…"}, separator,
			{"copy path", "Copy path"}, {"link", "Public link"},
		}},
		{"Command", -1, []menuItem{
			{"sync", "Sync directories…"}, {"check", "Compare directories"}, separator,
			{"rmdirs", "Remove empty directories…"}, {"cleanup", "Empty trash…"},
			{"size", "Disk usage (ncdu)"}, {"about", "Quota and usage"}, separator,
			{"serve", "Serve…"}, {"mount", "Mount…"}, {"services", "Services…"}, separator,
			{"jobs", "Jobs"}, {"log", "Log"}, {"new remote", "New remote…"},
		}},
		{"Options", -1, []menuItem{
			{"dry run", "Dry run"}, {"bwlimit", "Bandwidth limit…"}, separator,
			{"help", "Keys"}, {"quit", "Quit"},
		}},
		{"Right", 1, paneItems},
	}
}

// command finds a command of the palette by name
func (a *app) command(name string) (paletteCommand, bool) {
	for _, c := range a.commands() {
		if c.name == name {
			return c, true
		}
	}
	return paletteCommand{}, false
}

// menuForKey finds the menu that alt and the first letter of its title opens
func menuForKey(k string) (int, bool) {
	for i, m := range menuDefs() {
		if k == "alt+"+strings.ToLower(m.title[:1]) {
			return i, true
		}
	}
	return 0, false
}

// hotkeys picks a different letter of each label to choose it with
func hotkeys(items []menuItem) []int {
	used := map[rune]bool{}
	out := make([]int, len(items))
	for i, it := range items {
		out[i] = -1
		for j, r := range []rune(it.label) {
			r = unicode.ToLower(r)
			if unicode.IsLetter(r) && !used[r] {
				used[r] = true
				out[i] = j
				break
			}
		}
	}
	return out
}

// menuBar draws the first row: the menu titles, the badges and the jobs
func (a *app) menuBar() string {
	open := -1
	for _, o := range a.overlays {
		if m, ok := o.(*menuDialog); ok {
			open = m.menu
		}
	}
	var sb strings.Builder
	x := 1
	sb.WriteString(" ")
	a.menuX = a.menuX[:0]
	for i, m := range menuDefs() {
		a.menuX = append(a.menuX, x)
		if i == open {
			sb.WriteString(stylePillActive.Render(" " + m.title + " "))
		} else {
			sb.WriteString(" " + styleKey.Render(m.title[:1]) + lipgloss.NewStyle().Foreground(lipgloss.Color(pal.subtext)).Render(m.title[1:]) + " ")
		}
		sb.WriteString("  ")
		x += len(m.title) + 4
	}
	left := sb.String()
	right := a.badges()
	gap := a.width - lipgloss.Width(left) - lipgloss.Width(right) - 1
	if gap < 1 {
		return fit(left+" "+right, a.width)
	}
	return left + strings.Repeat(" ", gap) + right + " "
}

// badges shows the settings that change behaviour and the running jobs
func (a *app) badges() string {
	var badges []string
	if fs.GetConfig(a.ctx).DryRun {
		badges = append(badges, styleBadgeDanger.Render(" DRY RUN "))
	}
	if a.readOnly {
		badges = append(badges, styleBadge.Render(" READ ONLY "))
	}
	if a.filtersActive() {
		badges = append(badges, styleBadge.Render(" FILTERS "))
	}
	if a.bwlimit != "" {
		badges = append(badges, styleBadgeInfo.Render(" bwlimit "+a.bwlimit+" "))
	}
	if n := a.logs.errorCount(); n > 0 {
		badges = append(badges, styleError.Render(plural(n, "error")+" (L)"))
	}
	if n := a.runningJobs(); n > 0 {
		var speed float64
		for _, j := range a.jobs {
			if !j.finished {
				speed += j.stats.speed
			}
		}
		text := "⟳ " + plural(n, "job")
		if speed > 0 {
			text += " · " + sizeText(int64(speed)) + "/s"
		}
		badges = append(badges, lipgloss.NewStyle().Foreground(colorTeal).Render(text))
	}
	return strings.Join(badges, " ")
}

// menuDialog is an open menu
type menuDialog struct {
	menu   int
	cursor int
	zs     []zone
}

func (d *menuDialog) zones() []zone { return d.zs }

func newMenuDialog(menu int) *menuDialog {
	d := &menuDialog{menu: menu}
	d.cursor = d.next(-1, 1)
	return d
}

// next finds the next item from i in direction dir that is not a separator
func (d *menuDialog) next(i, dir int) int {
	items := menuDefs()[d.menu].items
	for k := 0; k < len(items); k++ {
		i = (i + dir + len(items)) % len(items)
		if items[i].name != "" {
			return i
		}
	}
	return 0
}

func (d *menuDialog) run(a *app, it menuItem) tea.Cmd {
	a.removeOverlay(d)
	def := menuDefs()[d.menu]
	if def.pane >= 0 {
		a.active = def.pane
	}
	c, ok := a.command(it.name)
	if !ok {
		return nil
	}
	return c.run()
}

func (d *menuDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	defs := menuDefs()
	items := defs[d.menu].items
	switch k.String() {
	case "esc", "f9", "q":
		return nil, true
	case "left", "h":
		d.menu = (d.menu + len(defs) - 1) % len(defs)
		d.cursor = d.next(-1, 1)
	case "right", "l", "tab":
		d.menu = (d.menu + 1) % len(defs)
		d.cursor = d.next(-1, 1)
	case "up", "k":
		d.cursor = d.next(d.cursor, -1)
	case "down", "j":
		d.cursor = d.next(d.cursor, 1)
	case "enter":
		return d.run(a, items[d.cursor]), true
	default:
		if i, ok := menuForKey(k.String()); ok {
			d.menu = i
			d.cursor = d.next(-1, 1)
			return nil, false
		}
		hot := hotkeys(items)
		for i, it := range items {
			if hot[i] >= 0 && strings.EqualFold(string([]rune(it.label)[hot[i]]), k.String()) {
				return d.run(a, it), true
			}
		}
	}
	return nil, false
}

// pos puts the menu under its title
func (d *menuDialog) pos(a *app) (int, int) {
	x := 0
	if d.menu < len(a.menuX) {
		x = a.menuX[d.menu]
	}
	return x, 1
}

func (d *menuDialog) view(a *app) string {
	items := menuDefs()[d.menu].items
	hot := hotkeys(items)
	labelW, keyW := 0, 0
	keyOf := func(it menuItem) string {
		if c, ok := a.command(it.name); ok && c.binding != nil {
			return c.binding.Help().Key
		}
		return ""
	}
	for _, it := range items {
		labelW = max(labelW, lipgloss.Width(it.label)+2)
		keyW = max(keyW, lipgloss.Width(keyOf(it)))
	}
	inner := labelW + keyW + 4
	var lines []string
	d.zs = d.zs[:0]
	for i, it := range items {
		if it.name != "" {
			item := it
			d.zs = append(d.zs, zone{x: 1, y: 1 + i, w: inner, act: func() (tea.Cmd, bool) {
				return d.run(a, item), true
			}})
		}
		if it.name == "" {
			lines = append(lines, styleBorder.Render(strings.Repeat("─", inner)))
			continue
		}
		label := it.label
		if it.name == "dry run" {
			if fs.GetConfig(a.ctx).DryRun {
				label = "● " + label
			} else {
				label = "○ " + label
			}
		}
		bg := lipgloss.NewStyle()
		bar := " "
		if i == d.cursor {
			bg, bar = styleCursor, "▌"
		}
		var segs []seg
		segs = append(segs, seg{bar + " ", styleBorderFocus})
		r := []rune(label)
		offset := len(r) - len([]rune(it.label))
		h := hot[i]
		if h >= 0 {
			h += offset
			segs = append(segs, seg{string(r[:h]), lipgloss.NewStyle()}, seg{string(r[h]), styleKey.Underline(true)}, seg{string(r[h+1:]), lipgloss.NewStyle()})
		} else {
			segs = append(segs, seg{label, lipgloss.NewStyle()})
		}
		segs = append(segs, seg{strings.Repeat(" ", max(labelW-len(r), 0)), lipgloss.NewStyle()}, seg{alignRight(keyOf(it), keyW) + " ", styleDim})
		lines = append(lines, paintRow(bg, segs...))
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(styleBorderFocus.GetForeground()).
		Render(strings.Join(lines, "\n"))
}

func (d *menuDialog) hints() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("left"), key.WithHelp("←→", "menus")),
		hintChoose,
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "run")),
		key.NewBinding(key.WithKeys("x"), key.WithHelp("letter", "run that item")),
		hintClose,
	}
}
