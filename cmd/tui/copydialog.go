//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/rclone/rclone/fs"
)

// The toggles of the copy dialog, in focus order. They are shown in
// two columns, so each pair is one row.
const (
	optSkipExisting = iota
	optAsk
	optUpdate
	optEmptyDirs
	optChecksum
	optDryRun
	optMove
	optCount
)

var optLabels = [optCount]string{
	optSkipExisting: "Skip files that exist",
	optAsk:          "Ask before replacing",
	optUpdate:       "Only if newer",
	optEmptyDirs:    "Copy empty directories",
	optChecksum:     "Check with hashes",
	optDryRun:       "Dry run (only show)",
	optMove:         "Delete source (move)",
}

// remembered are the options that the next copy dialog starts with
var remembered = []int{optSkipExisting, optAsk, optUpdate, optEmptyDirs, optChecksum}

// Focus positions after the inputs and the toggles
const (
	focusDest = iota
	focusPattern
	focusOpts
	focusCopy  = focusOpts + optCount
	focusBack  = focusCopy + 1
	focusClose = focusCopy + 2
	focusCount = focusCopy + 3
)

// copyDialog asks where to copy or move the selection, and how
type copyDialog struct {
	src     location
	items   []entry
	dest    textinput.Model
	pattern textinput.Model
	opts    [optCount]bool
	focus   int
	err     string
	zs      []zone
}

func newCopyDialog(a *app, src, dst location, items []entry, move bool) *copyDialog {
	d := &copyDialog{src: src, items: items}
	d.dest = fieldInput(dst.String(), "")
	d.pattern = fieldInput("", "all files, or a pattern such as *.jpg")
	d.pattern.Blur()
	d.opts[optEmptyDirs] = true
	if a.copyOpts != nil {
		for _, i := range remembered {
			d.opts[i] = a.copyOpts[i]
		}
	}
	d.opts[optDryRun] = fs.GetConfig(a.ctx).DryRun
	d.opts[optMove] = move
	return d
}

func (d *copyDialog) verb() string {
	if d.opts[optMove] {
		return "Move"
	}
	return "Copy"
}

// what names the selection, e.g. "2 items" or "notes.txt"
func (d *copyDialog) what() string {
	if len(d.items) == 1 {
		return d.items[0].name
	}
	return plural(len(d.items), "item")
}

// flags returns the rclone flags for the options
func (d *copyDialog) flags(dir bool) []string {
	var out []string
	if d.opts[optSkipExisting] {
		out = append(out, "--ignore-existing")
	}
	if d.opts[optAsk] && !d.opts[optSkipExisting] {
		out = append(out, "--interactive")
	}
	if d.opts[optUpdate] {
		out = append(out, "--update")
	}
	if d.opts[optChecksum] {
		out = append(out, "--checksum")
	}
	if p := strings.TrimSpace(d.pattern.Value()); p != "" {
		out = append(out, "--include", p)
	}
	if dir && d.opts[optEmptyDirs] {
		out = append(out, "--create-empty-src-dirs")
	}
	if dir && d.opts[optMove] {
		out = append(out, "--delete-empty-src-dirs")
	}
	if d.opts[optDryRun] {
		out = append(out, "--dry-run")
	}
	return out
}

// commands returns the rclone command lines for the dialog as it is now
func (d *copyDialog) commands(dst location) []string {
	file, dir := "copyto", "copy"
	if d.opts[optMove] {
		file, dir = "moveto", "move"
	}
	var cmds []string
	for _, it := range d.items {
		verb := file
		if it.isDir {
			verb = dir
		}
		args := append([]string{verb}, d.flags(it.isDir)...)
		args = append(args, d.src.child(it.name).String(), dst.child(it.name).String())
		cmds = append(cmds, commandLine(args...))
	}
	return cmds
}

// commandLine is like command but quotes the arguments of flags too
func commandLine(args ...string) string {
	parts := []string{"rclone"}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--") {
			parts = append(parts, arg)
		} else {
			parts = append(parts, quote(arg))
		}
	}
	return strings.Join(parts, " ")
}

// fieldInput is a text input drawn on a shaded field
func fieldInput(value, placeholder string) textinput.Model {
	in := newInput("", value)
	bg := lipgloss.Color(pal.surface0)
	fg := lipgloss.Color(pal.text)
	st := in.Styles()
	st.Focused.Text = st.Focused.Text.Foreground(fg).Background(bg)
	st.Blurred.Text = st.Blurred.Text.Foreground(fg).Background(bg)
	st.Focused.Placeholder = st.Focused.Placeholder.Background(bg)
	st.Blurred.Placeholder = st.Blurred.Placeholder.Background(bg)
	st.Focused.Prompt = st.Focused.Prompt.Background(bg)
	st.Blurred.Prompt = st.Blurred.Prompt.Background(bg)
	in.SetStyles(st)
	in.Placeholder = placeholder
	return in
}

// start checks the dialog and starts the copy, after asking about
// files that exist if that option is on
func (d *copyDialog) start(a *app, foreground bool) (tea.Cmd, error) {
	dst, err := parseLocation(strings.TrimSpace(d.dest.Value()))
	if err != nil {
		return nil, err
	}
	if dst == d.src {
		return nil, errors.New("the destination is the directory the items are in")
	}
	for _, it := range d.items {
		if it.isDir && d.src.child(it.name).contains(dst) {
			return nil, fmt.Errorf("can't put %q inside itself", it.name)
		}
	}
	opts := d.opts
	a.copyOpts = &opts
	opt := transferOpt{move: opts[optMove], emptyDirs: opts[optEmptyDirs], pattern: strings.TrimSpace(d.pattern.Value())}
	if opts[optAsk] && !opts[optSkipExisting] && !opts[optDryRun] {
		return d.askFirst(a, dst, opt, foreground), nil
	}
	return d.run(a, dst, opt, foreground)
}

// askFirst looks for files that would be replaced and asks about each
// one before it starts the copy
func (d *copyDialog) askFirst(a *app, dst location, opt transferOpt, foreground bool) tea.Cmd {
	var found []conflict
	src, items := d.src, d.items
	return a.startJob(jobSpec{
		title: "look for files that exist in " + dst.String(),
		quiet: true,
		run: func(ctx context.Context) (err error) {
			found, err = findConflicts(ctx, src, items, dst, opt)
			return err
		},
		done: func(j *job) tea.Cmd {
			if j.err != nil {
				return nil
			}
			if len(found) == 0 {
				return d.runOrReport(a, dst, opt, foreground)
			}
			a.pushOverlay(&conflictDialog{
				conflicts: found,
				dst:       dst,
				onDone: func(skip []bool) tea.Cmd {
					opt.skipFiles = map[string]bool{}
					opt.skipIn = map[string][]string{}
					for i, c := range found {
						switch {
						case !skip[i]:
						case c.rel == "":
							opt.skipFiles[c.item] = true
						default:
							opt.skipIn[c.item] = append(opt.skipIn[c.item], c.rel)
						}
					}
					return d.runOrReport(a, dst, opt, foreground)
				},
			})
			return nil
		},
	})
}

func (d *copyDialog) runOrReport(a *app, dst location, opt transferOpt, foreground bool) tea.Cmd {
	cmd, err := d.run(a, dst, opt, foreground)
	if err != nil {
		a.setError(err)
	}
	return cmd
}

// run starts the copy job
func (d *copyDialog) run(a *app, dst location, opt transferOpt, foreground bool) (tea.Cmd, error) {
	opts := d.opts
	src, items := d.src, d.items
	title := fmt.Sprintf("%s %s → %s", strings.ToLower(d.verb()), d.what(), dst)
	if opts[optDryRun] {
		title += " (dry run)"
	}
	touches := []location{dst}
	if opt.move {
		touches = append(touches, src)
	}
	j, cmd := a.runJob(jobSpec{
		title:   title,
		cmds:    d.commands(dst),
		touches: touches,
		run: func(ctx context.Context) error {
			ctx, ci := fs.AddConfig(ctx)
			ci.IgnoreExisting = opts[optSkipExisting]
			ci.UpdateOlder = opts[optUpdate]
			ci.CheckSum = opts[optChecksum]
			ci.DryRun = opts[optDryRun]
			return transferItems(ctx, src, items, dst, opt)
		},
	})
	if j == nil {
		return nil, errors.New("the job could not start")
	}
	for _, p := range a.panes {
		if p.loc == src {
			p.marks = map[string]bool{}
		}
	}
	if foreground {
		a.pushOverlay(&progressDialog{j: j})
	}
	return cmd, nil
}

func (d *copyDialog) setFocus(f int) {
	d.focus = (f + focusCount) % focusCount
	d.dest.Blur()
	d.pattern.Blur()
	switch d.focus {
	case focusDest:
		d.dest.Focus()
	case focusPattern:
		d.pattern.Focus()
	}
}

// activate does what the button at focus f does
func (d *copyDialog) activate(a *app, f int) (tea.Cmd, bool) {
	if f == focusClose {
		return nil, true
	}
	a.removeOverlay(d)
	cmd, err := d.start(a, f != focusBack)
	if err != nil {
		a.pushOverlay(d)
		d.err = err.Error()
		return nil, false
	}
	return cmd, true
}

func (d *copyDialog) toggle(i int) {
	d.opts[i] = !d.opts[i]
	d.setFocus(focusOpts + i)
}

func (d *copyDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	k, isKey := msg.(tea.KeyPressMsg)
	if isKey {
		switch k.String() {
		case "esc":
			return nil, true
		case "tab", "down":
			d.setFocus(d.focus + 1)
			return nil, false
		case "shift+tab", "up":
			d.setFocus(d.focus - 1)
			return nil, false
		case "enter":
			f := d.focus
			if f < focusCopy {
				f = focusCopy
			}
			return d.activate(a, f)
		}
		if d.focus >= focusOpts && d.focus < focusCopy {
			switch k.String() {
			case "space", "x":
				d.toggle(d.focus - focusOpts)
			case "left", "right", "h", "l":
				// The toggles are in two columns
				if n := (d.focus - focusOpts) ^ 1; n < optCount {
					d.setFocus(focusOpts + n)
				}
			}
			return nil, false
		}
		if d.focus >= focusCopy {
			switch k.String() {
			case "left", "h":
				d.setFocus(max(d.focus-1, focusCopy))
			case "right", "l":
				d.setFocus(min(d.focus+1, focusClose))
			}
			return nil, false
		}
		d.err = ""
	}
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg:
		var cmd tea.Cmd
		if d.focus == focusDest {
			d.dest, cmd = d.dest.Update(msg)
		} else if d.focus == focusPattern {
			d.pattern, cmd = d.pattern.Update(msg)
		}
		return cmd, false
	}
	return nil, false
}

func (d *copyDialog) view(a *app) string {
	width := dialogWidth(a, 78)
	inner := width - 4
	text := lipgloss.NewStyle().Foreground(lipgloss.Color(pal.text))
	fieldW := inner - 9
	field := func(in *textinput.Model) string {
		in.SetWidth(fieldW - 2)
		v := in.View()
		pad := max(fieldW-1-lipgloss.Width(v), 0)
		return styleField.Render(" ") + v + styleField.Render(strings.Repeat(" ", pad))
	}
	d.zs = d.zs[:0]
	var body []string
	add := func(line string, act func() (tea.Cmd, bool)) {
		if act != nil {
			d.zs = append(d.zs, zone{x: dialogX, y: dialogY + len(body), w: inner, act: act})
		}
		body = append(body, line)
	}
	add(styleDim.Render(fit("to", 8))+field(&d.dest), func() (tea.Cmd, bool) { d.setFocus(focusDest); return nil, false })
	add("", nil)
	add(styleDim.Render(fit("only", 8))+field(&d.pattern), func() (tea.Cmd, bool) { d.setFocus(focusPattern); return nil, false })
	add("", nil)
	colW := inner / 2
	for row := 0; row*2 < optCount; row++ {
		var line string
		for col := 0; col < 2; col++ {
			i := row*2 + col
			if i >= optCount {
				break
			}
			mark, mst := "○", styleDim
			if d.opts[i] {
				mark, mst = "●", styleOK
			}
			lst := text
			if d.focus == focusOpts+i {
				lst = stylePillPath.Bold(true)
			}
			line += mst.Render(mark+" ") + lst.Render(fit(optLabels[i], colW-3)) + " "
			d.zs = append(d.zs, zone{x: dialogX + col*colW, y: dialogY + len(body), w: colW, act: func() (tea.Cmd, bool) {
				d.toggle(i)
				return nil, false
			}})
		}
		body = append(body, line)
	}
	add("", nil)
	if dst, err := parseLocation(strings.TrimSpace(d.dest.Value())); err == nil {
		cmds := d.commands(dst)
		line := cmds[0]
		if len(cmds) > 1 {
			line += fmt.Sprintf("  (+%d more)", len(cmds)-1)
		}
		add(styleDim.Italic(true).Render(fit(line, inner)), nil)
	}
	if d.err != "" {
		add(styleError.Render(fit(d.err, inner)), nil)
	}
	add("", nil)
	buttons := []struct {
		label string
		focus int
	}{{d.verb(), focusCopy}, {"In background", focusBack}, {"Cancel", focusClose}}
	var bl string
	for _, b := range buttons {
		st := styleButton
		if d.focus == b.focus {
			st = styleButtonFocus
		}
		r := st.Render(b.label)
		f := b.focus
		d.zs = append(d.zs, zone{x: dialogX + lipgloss.Width(bl), y: dialogY + len(body), w: lipgloss.Width(r), act: func() (tea.Cmd, bool) {
			return d.activate(a, f)
		}})
		bl += r + "  "
	}
	hint := styleDim.Render("tab next · space toggle")
	gap := inner - lipgloss.Width(bl) - lipgloss.Width(hint)
	body = append(body, bl+strings.Repeat(" ", max(gap, 1))+hint)

	title := fmt.Sprintf("%s %s (%s)", d.verb(), d.what(), summary(d.items))
	return dialogCard(title, body, width, styleBorderFocus)
}

func (d *copyDialog) zones() []zone { return d.zs }

func (d *copyDialog) hints() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", strings.ToLower(d.verb()))),
		key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next")),
		key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "toggle")),
		hintEsc,
	}
}

// progressDialog follows a job in the foreground
type progressDialog struct {
	j     *job
	focus int
	zs    []zone
}

func (d *progressDialog) press(a *app, button int) (tea.Cmd, bool) {
	if button == 1 {
		a.cancelJob(d.j)
	}
	return nil, true
}

func (d *progressDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case jobDoneMsg:
		return nil, msg.j == d.j
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "b":
			return nil, true
		case "x":
			return d.press(a, 1)
		case "tab", "left", "right", "h", "l":
			d.focus ^= 1
		case "enter":
			return d.press(a, d.focus)
		}
	}
	return nil, d.j.finished
}

func (d *progressDialog) view(a *app) string {
	width := dialogWidth(a, 80)
	inner := width - 4
	text := lipgloss.NewStyle().Foreground(lipgloss.Color(pal.text))
	st := d.j.stats
	var body []string
	current, filePct := "", -1.0
	if len(st.transferring) > 0 {
		tr := st.transferring[0]
		current = tr.name
		filePct = float64(tr.percent) / 100
	}
	body = append(body, styleDim.Render(fit("now", 7))+text.Render(fit(current, inner-7)))
	body = append(body, "")
	barW := inner - 13
	bar := func(name string, f float64) string {
		if f < 0 {
			return styleDim.Render(fit(name, 7)) + a.spinner.View()
		}
		return styleDim.Render(fit(name, 7)) + newProgressBar(barW).ViewAs(f) + text.Render(fmt.Sprintf(" %4d%%", int(f*100)))
	}
	body = append(body, bar("file", filePct))
	body = append(body, bar("total", st.fraction()))
	body = append(body, "")
	body = append(body, text.Render(fit(st.text(), inner)))
	body = append(body, "")
	d.zs = d.zs[:0]
	var bl string
	for i, b := range []string{"In background", "Cancel job"} {
		bst := styleButton
		if i == d.focus {
			bst = styleButtonFocus
			if i == 1 {
				bst = styleDangerFocus
			}
		}
		r := bst.Render(b)
		button := i
		d.zs = append(d.zs, zone{x: dialogX + lipgloss.Width(bl), y: dialogY + len(body), w: lipgloss.Width(r), act: func() (tea.Cmd, bool) {
			return d.press(a, button)
		}})
		bl += r + "  "
	}
	body = append(body, bl)
	verb := "Copying"
	if strings.HasPrefix(d.j.spec.title, "move") {
		verb = "Moving"
	}
	return dialogCard(verb+" · "+duration(d.j.elapsed()), body, width, styleBorderFocus)
}

func (d *progressDialog) zones() []zone { return d.zs }

func (d *progressDialog) hints() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("b"), key.WithHelp("esc/b", "in background")),
		key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "cancel job")),
	}
}

// The choices of the conflict dialog
const (
	choiceReplace = iota
	choiceSkip
	choiceReplaceAll
	choiceSkipAll
	choiceCancel
)

// conflictDialog asks what to do with each file that exists
type conflictDialog struct {
	conflicts []conflict
	dst       location
	i         int
	skip      []bool
	focus     int
	onDone    func(skip []bool) tea.Cmd
	zs        []zone
}

func (d *conflictDialog) decide(a *app, choice int) (tea.Cmd, bool) {
	if d.skip == nil {
		d.skip = make([]bool, len(d.conflicts))
	}
	switch choice {
	case choiceReplace, choiceSkip:
		d.skip[d.i] = choice == choiceSkip
		d.i++
	case choiceReplaceAll, choiceSkipAll:
		for k := d.i; k < len(d.conflicts); k++ {
			d.skip[k] = choice == choiceSkipAll
		}
		d.i = len(d.conflicts)
	default:
		a.setStatus("Copy cancelled")
		return nil, true
	}
	if d.i < len(d.conflicts) {
		return nil, false
	}
	a.removeOverlay(d)
	return d.onDone(d.skip), true
}

func (d *conflictDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	switch k.String() {
	case "r":
		return d.decide(a, choiceReplace)
	case "s":
		return d.decide(a, choiceSkip)
	case "R":
		return d.decide(a, choiceReplaceAll)
	case "S":
		return d.decide(a, choiceSkipAll)
	case "esc":
		return d.decide(a, choiceCancel)
	case "tab", "right", "l":
		d.focus = (d.focus + 1) % 5
	case "shift+tab", "left", "h":
		d.focus = (d.focus + 4) % 5
	case "enter":
		return d.decide(a, d.focus)
	}
	return nil, false
}

// describe shows the size and time of e, and marks the newer side
func describe(e fs.DirEntry, newer bool) string {
	s := sizeText(e.Size()) + " · " + e.ModTime(context.Background()).Local().Format("2006-01-02 15:04")
	if newer {
		s += "  " + styleOK.Render("newer")
	}
	return s
}

func (d *conflictDialog) view(a *app) string {
	width := dialogWidth(a, 78)
	inner := width - 4
	c := d.conflicts[d.i]
	where := d.dst.child(path.Join(c.item, c.rel)).String()
	ctx := context.Background()
	srcNewer := c.src.ModTime(ctx).After(c.dst.ModTime(ctx))
	body := []string{
		"This file exists in the destination and is different:",
		styleKey.Render(strings.TrimRight(fitLeft(where, inner), " ")),
		"",
		styleDim.Render("source       ") + describe(c.src, srcNewer),
		styleDim.Render("destination  ") + describe(c.dst, !srcNewer),
		"",
	}
	d.zs = d.zs[:0]
	var bl string
	for i, b := range []string{"r Replace", "s Skip", "R Replace all", "S Skip all", "Cancel"} {
		st := styleButton
		if i == d.focus {
			st = styleButtonFocus
		}
		r := st.Render(b)
		choice := i
		d.zs = append(d.zs, zone{x: dialogX + lipgloss.Width(bl), y: dialogY + len(body), w: lipgloss.Width(r), act: func() (tea.Cmd, bool) {
			return d.decide(a, choice)
		}})
		bl += r + " "
	}
	body = append(body, bl)
	title := fmt.Sprintf("File exists (%d of %d)", d.i+1, len(d.conflicts))
	return dialogCard(title, body, width, styleBorderFocus)
}

func (d *conflictDialog) zones() []zone { return d.zs }

func (d *conflictDialog) hints() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "replace")),
		key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "skip")),
		key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "replace all")),
		key.NewBinding(key.WithKeys("S"), key.WithHelp("S", "skip all")),
		hintEsc,
	}
}
