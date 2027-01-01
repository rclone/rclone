//go:build !plan9 && !js && !aix

package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// overlay is a window drawn over the panes. The top overlay gets the
// key presses. All overlays get the other messages.
type overlay interface {
	// update handles msg and reports whether the overlay should close
	update(a *app, msg tea.Msg) (cmd tea.Cmd, done bool)
	// view draws the overlay including its border
	view(a *app) string
	// hints are the keys shown in the hint line
	hints() []key.Binding
}

var (
	hintEnter  = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "ok"))
	hintEsc    = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel"))
	hintClose  = key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "close"))
	hintYes    = key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "yes"))
	hintNo     = key.NewBinding(key.WithKeys("n"), key.WithHelp("n/esc", "no"))
	hintScroll = key.NewBinding(key.WithKeys("up"), key.WithHelp("↑↓/pgup/pgdn", "scroll"))
	hintChoose = key.NewBinding(key.WithKeys("up"), key.WithHelp("↑↓", "choose"))
	hintType   = key.NewBinding(key.WithKeys("x"), key.WithHelp("type", "filter"))
)

// zone is an area of an overlay that can be clicked. x and y count
// cells from the top left corner of the overlay.
type zone struct {
	x, y, w int
	// act runs on a click and reports whether the overlay should close
	act func() (tea.Cmd, bool)
}

// zoner is an overlay with areas that can be clicked
type zoner interface {
	zones() []zone
}

// Where the body of a dialogBox starts: after the border and padding
// on the left, and after the border, the title and a blank line on top
const (
	dialogX = 2
	dialogY = 3
)

// dialogWidth picks a width for a dialog that fits the screen
func dialogWidth(a *app, want int) int {
	return max(min(want, a.width-4), 20)
}

// dialogBox draws a dialog with a rounded border
func dialogBox(title string, body []string, width int, border lipgloss.Style) string {
	inner := width - 4
	var lines []string
	for _, l := range body {
		lines = append(lines, fit(l, inner))
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(border.GetForeground()).
		Padding(0, 1).
		Render(styleTitle.Render(fit(title, inner)) + "\n\n" + strings.Join(lines, "\n"))
}

// dialogCard draws a dialog. It is dialogBox under the name used by
// the newer dialogs.
func dialogCard(title string, body []string, width int, border lipgloss.Style) string {
	return dialogBox(title, body, width, border)
}

// wrapAll word wraps every line. Indented lines, such as lists, paths
// and commands, are not wrapped. They are cut when the box draws them.
func wrapAll(lines []string, width int) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(ansi.Strip(l), "  ") {
			out = append(out, l)
			continue
		}
		out = append(out, wrap(l, width)...)
	}
	return out
}

// pathLine shows a path after a label. A long path is cut at the start,
// because the end of a path is the part that tells paths apart.
func pathLine(a *app, label, path string) string {
	width := dialogWidth(a, 76) - 4 - 2 - ansi.StringWidth(label)
	return "  " + label + strings.TrimRight(fitLeft(path, width), " ")
}

// capLines keeps the first rows lines of body and marks the cut
func capLines(body []string, rows int) []string {
	if len(body) <= rows || rows < 2 {
		return body
	}
	return append(body[:rows-1], styleDim.Render("  …"))
}

// confirmDialog asks a yes or no question
type confirmDialog struct {
	title    string
	lines    []string
	yesText  string
	danger   bool
	focusYes bool
	onYes    func() tea.Cmd
	zs       []zone
}

func (d *confirmDialog) zones() []zone { return d.zs }

func (d *confirmDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	switch k.String() {
	case "y", "Y":
		return d.onYes(), true
	case "n", "N", "esc", "q":
		return nil, true
	case "left", "right", "tab", "shift+tab", "h", "l":
		d.focusYes = !d.focusYes
	case "enter":
		if d.focusYes {
			return d.onYes(), true
		}
		return nil, true
	}
	return nil, false
}

func (d *confirmDialog) view(a *app) string {
	width := dialogWidth(a, 76)
	body := capLines(wrapAll(d.lines, width-4), a.height-8)
	yesText := d.yesText
	if yesText == "" {
		yesText = "Yes"
	}
	no, yes := styleButtonFocus, styleButton
	if d.focusYes {
		no, yes = styleButton, styleButtonFocus
		if d.danger {
			yes = styleDangerFocus
		}
	}
	body = append(body, "")
	noText := no.Render("No")
	yesRendered := yes.Render(yesText)
	d.zs = []zone{
		{x: dialogX, y: dialogY + len(body), w: lipgloss.Width(noText), act: func() (tea.Cmd, bool) { return nil, true }},
		{x: dialogX + lipgloss.Width(noText) + 2, y: dialogY + len(body), w: lipgloss.Width(yesRendered), act: func() (tea.Cmd, bool) { return d.onYes(), true }},
	}
	body = append(body, noText+"  "+yesRendered)
	border := styleBorderFocus
	if d.danger {
		border = styleError
	}
	return dialogBox(d.title, body, width, border)
}

func (d *confirmDialog) hints() []key.Binding {
	return []key.Binding{hintYes, hintNo, key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "switch button"))}
}

// inputDialog asks for a line of text
type inputDialog struct {
	title    string
	lines    []string
	input    textinput.Model
	err      string
	onSubmit func(value string) (tea.Cmd, error)
	// complete, if set, finishes the value when tab is pressed
	complete func(value string) tea.Cmd
	options  []string // shown under the input after a completion
	zs       []zone
}

// completionMsg delivers the result of a tab completion
type completionMsg struct {
	target  *inputDialog
	value   string
	options []string
}

func newInputDialog(title string, lines []string, value string, onSubmit func(string) (tea.Cmd, error)) *inputDialog {
	d := &inputDialog{title: title, lines: lines, onSubmit: onSubmit}
	d.input = newInput("> ", value)
	return d
}

func (d *inputDialog) submit() (tea.Cmd, bool) {
	cmd, err := d.onSubmit(strings.TrimSpace(d.input.Value()))
	if err != nil {
		d.err = err.Error()
		return nil, false
	}
	return cmd, true
}

func (d *inputDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	if c, ok := msg.(completionMsg); ok {
		if c.target == d {
			d.input.SetValue(c.value)
			d.input.CursorEnd()
			d.options = c.options
		}
		return nil, false
	}
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc":
			return nil, true
		case "enter":
			return d.submit()
		case "tab":
			if d.complete != nil {
				return d.complete(d.input.Value()), false
			}
			return nil, false
		}
		d.err = ""
		d.options = nil
	}
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg:
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(msg)
		return cmd, false
	}
	return nil, false
}

func (d *inputDialog) view(a *app) string {
	width := dialogWidth(a, 76)
	inner := width - 4
	d.input.SetWidth(width - 7)
	body := wrapAll(d.lines, inner)
	if len(body) > 0 {
		body = append(body, "")
	}
	body = append(body, d.input.View())
	if len(d.options) > 0 {
		body = append(body, wrapAll([]string{styleDim.Render(strings.Join(d.options, "  "))}, inner)...)
	}
	if d.err != "" {
		body = append(body, "")
		body = append(body, wrapAll([]string{styleError.Render(d.err)}, inner)...)
	}
	body = append(body, "")
	ok, cancel := styleButtonFocus.Render("OK"), styleButton.Render("Cancel")
	d.zs = []zone{
		{x: dialogX, y: dialogY + len(body), w: lipgloss.Width(ok), act: d.submit},
		{x: dialogX + lipgloss.Width(ok) + 2, y: dialogY + len(body), w: lipgloss.Width(cancel), act: func() (tea.Cmd, bool) { return nil, true }},
	}
	body = append(body, ok+"  "+cancel)
	return dialogBox(d.title, body, width, styleBorderFocus)
}

func (d *inputDialog) zones() []zone { return d.zs }

var hintComplete = key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "complete"))

func (d *inputDialog) hints() []key.Binding {
	if d.complete != nil {
		return []key.Binding{hintEnter, hintComplete, hintEsc}
	}
	return []key.Binding{hintEnter, hintEsc}
}

// wheelDelta returns -1 for the mouse wheel up, 1 for down and 0 for
// sideways
func wheelDelta(m tea.MouseWheelMsg) int {
	switch m.Button {
	case tea.MouseWheelUp:
		return -1
	case tea.MouseWheelDown:
		return 1
	}
	return 0
}

// pickItem is one choice in a pickList
type pickItem struct {
	label  string
	detail string
	hint   string
	value  string
	run    func() tea.Cmd
}

// pickList is a list of choices that is filtered by typing
type pickList struct {
	items   []pickItem
	visible []int
	cursor  int
	offset  int
	input   textinput.Model
}

func newPickList(items []pickItem, selected string) *pickList {
	l := &pickList{items: items, input: newInput("/ ", "")}
	l.input.Placeholder = "type to filter"
	l.refilter()
	for i, idx := range l.visible {
		if selected != "" && l.items[idx].value == selected {
			l.cursor = i
		}
	}
	return l
}

func (l *pickList) refilter() {
	words := strings.Fields(strings.ToLower(l.input.Value()))
	l.visible = l.visible[:0]
	var later []int
	for i, it := range l.items {
		text := strings.ToLower(it.label + " " + it.detail)
		ok := true
		for _, w := range words {
			if !strings.Contains(text, w) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		// Labels that start with the filter come first
		if len(words) > 0 && !strings.HasPrefix(strings.ToLower(it.label), words[0]) {
			later = append(later, i)
			continue
		}
		l.visible = append(l.visible, i)
	}
	l.visible = append(l.visible, later...)
	l.cursor = 0
	l.offset = 0
}

func (l *pickList) selected() *pickItem {
	if l.cursor < 0 || l.cursor >= len(l.visible) {
		return nil
	}
	return &l.items[l.visible[l.cursor]]
}

// update moves the cursor or edits the filter
func (l *pickList) update(msg tea.Msg) tea.Cmd {
	if w, ok := msg.(tea.MouseWheelMsg); ok {
		l.cursor = max(min(l.cursor+wheelDelta(w), len(l.visible)-1), 0)
		return nil
	}
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "up", "ctrl+k", "ctrl+p":
			l.cursor = max(l.cursor-1, 0)
			return nil
		case "down", "ctrl+j", "ctrl+n":
			l.cursor = min(l.cursor+1, len(l.visible)-1)
			return nil
		case "pgup":
			l.cursor = max(l.cursor-10, 0)
			return nil
		case "pgdown":
			l.cursor = min(l.cursor+10, len(l.visible)-1)
			return nil
		}
	}
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg:
		before := l.input.Value()
		var cmd tea.Cmd
		l.input, cmd = l.input.Update(msg)
		if l.input.Value() != before {
			l.refilter()
		}
		return cmd
	}
	return nil
}

// view draws the filter and up to rows items
func (l *pickList) view(width, rows int) []string {
	l.input.SetWidth(width - 3)
	lines := []string{l.input.View()}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	if l.cursor >= l.offset+rows {
		l.offset = l.cursor - rows + 1
	}
	end := min(l.offset+rows, len(l.visible))
	nameWidth := 0
	for _, it := range l.items {
		nameWidth = max(nameWidth, ansi.StringWidth(it.label))
	}
	nameWidth = min(nameWidth, width/3)
	hintWidth := 0
	for _, it := range l.items {
		hintWidth = max(hintWidth, ansi.StringWidth(it.hint))
	}
	for i := l.offset; i < end; i++ {
		it := l.items[l.visible[i]]
		textWidth := width - 2 - hintWidth - 1
		label, detail := fit(it.label, nameWidth), it.detail
		hint := alignRight(it.hint, hintWidth)
		var line string
		if i == l.cursor {
			line = styleCursor.Render("› " + fit(label+"  "+detail, textWidth) + " " + hint)
		} else {
			line = "  " + fit(label+"  "+styleDim.Render(detail), textWidth) + " " + styleDim.Render(hint)
		}
		lines = append(lines, line)
	}
	if len(l.visible) == 0 {
		lines = append(lines, styleDim.Render("  (no matches)"))
	}
	return lines
}

// pickerDialog lets the user choose from a filtered list
type pickerDialog struct {
	title    string
	lines    []string
	list     *pickList
	onPick   func(it pickItem) tea.Cmd
	onCustom func(text string) (tea.Cmd, error)
	err      string
	zs       []zone
}

func (d *pickerDialog) zones() []zone { return d.zs }

// choose runs the selected item
func (d *pickerDialog) choose(a *app) (tea.Cmd, bool) {
	it := d.list.selected()
	if it == nil {
		return nil, false
	}
	// Close first, as the choice can open another overlay or act on the panes
	a.removeOverlay(d)
	if it.run != nil {
		return it.run(), true
	}
	return d.onPick(*it), true
}

func (d *pickerDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc":
			return nil, true
		case "enter":
			if d.list.selected() != nil {
				return d.choose(a)
			}
			if d.onCustom != nil {
				cmd, err := d.onCustom(strings.TrimSpace(d.list.input.Value()))
				if err != nil {
					d.err = err.Error()
					return nil, false
				}
				return cmd, true
			}
			return nil, false
		}
		d.err = ""
	}
	return d.list.update(msg), false
}

func (d *pickerDialog) view(a *app) string {
	width := dialogWidth(a, 80)
	body := wrapAll(d.lines, width-4)
	if len(body) > 0 {
		body = append(body, "")
	}
	rows := max(a.height-12-len(body), 3)
	rows = min(rows, max(len(d.list.items), 1))
	// The first line of the list is the filter, then the items
	first := len(body) + 1
	lines := d.list.view(width-4, rows)
	d.zs = d.zs[:0]
	for k := 0; k < len(lines)-1 && d.list.offset+k < len(d.list.visible); k++ {
		i := d.list.offset + k
		d.zs = append(d.zs, zone{x: dialogX, y: dialogY + first + k, w: width - 4, act: func() (tea.Cmd, bool) {
			d.list.cursor = i
			return d.choose(a)
		}})
	}
	body = append(body, lines...)
	if d.err != "" {
		body = append(body, "", styleError.Render(d.err))
	}
	return dialogBox(d.title, body, width, styleBorderFocus)
}

func (d *pickerDialog) hints() []key.Binding {
	return []key.Binding{hintChoose, hintType, hintEnter, hintEsc}
}

// textDialog shows text that can be scrolled. The text can arrive later.
type textDialog struct {
	title   string
	lines   []string
	loading bool
	err     error
	vp      viewport.Model
	wide    bool
	onKey   func(k tea.KeyPressMsg) (tea.Cmd, bool)
	onClose func()
}

// textMsg delivers the text for a textDialog
type textMsg struct {
	target *textDialog
	lines  []string
	err    error
}

func newTextDialog(title string, lines []string) *textDialog {
	return &textDialog{title: title, lines: lines, vp: viewport.New()}
}

func (d *textDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case textMsg:
		if msg.target == d {
			d.loading = false
			d.lines = msg.lines
			d.err = msg.err
		}
		return nil, false
	case tea.KeyPressMsg:
		if d.onKey != nil {
			if cmd, handled := d.onKey(msg); handled {
				return cmd, false
			}
		}
		switch msg.String() {
		case "esc", "q", "enter":
			if d.onClose != nil {
				d.onClose()
			}
			return nil, true
		case "g", "home":
			d.vp.GotoTop()
			return nil, false
		case "G", "end":
			d.vp.GotoBottom()
			return nil, false
		}
		var cmd tea.Cmd
		d.vp, cmd = d.vp.Update(msg)
		return cmd, false
	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		d.vp, cmd = d.vp.Update(msg)
		return cmd, false
	}
	return nil, false
}

func (d *textDialog) view(a *app) string {
	want := 90
	if d.wide {
		want = a.width
	}
	width := dialogWidth(a, want)
	inner := width - 4
	var body []string
	switch {
	case d.loading:
		body = []string{a.spinner.View() + " loading…"}
	case d.err != nil:
		body = wrapAll([]string{styleError.Render(d.err.Error())}, inner)
		if len(d.lines) > 0 {
			body = append(body, "")
		}
	}
	if !d.loading {
		body = append(body, wrapAll(d.lines, inner)...)
	}
	height := min(len(body), max(a.height-8, 3))
	d.vp.SetWidth(inner)
	d.vp.SetHeight(height)
	d.vp.SetContentLines(body)
	content := d.vp.View()
	title := d.title
	if d.vp.TotalLineCount() > height {
		title += styleDim.Render(" (" + percent(d.vp.ScrollPercent()) + ")")
	}
	return dialogBox(title, strings.Split(content, "\n"), width, styleBorderFocus)
}

func (d *textDialog) hints() []key.Binding {
	return []key.Binding{hintScroll, hintClose}
}

func percent(f float64) string {
	return fmt.Sprintf("%d%%", int(f*100))
}
