//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
)

// selectedRemote returns the remote under the cursor in the remotes list
func (a *app) selectedRemote() (*entry, bool) {
	p := a.panes[a.active]
	e := p.current()
	if e == nil || !p.loc.isRemotes() {
		return nil, false
	}
	if !e.isRemote() {
		a.setError(errors.New("this is the local disk, not a remote"))
		return nil, false
	}
	if e.source != "file" {
		a.setError(fmt.Errorf("%s is set by environment variables, so it can't be changed here", e.name))
		return nil, false
	}
	return e, true
}

// reloadRemotes lists the remotes again in the panes that show them
func (a *app) reloadRemotes() tea.Cmd {
	return a.invalidate(remotesLocation)
}

func (a *app) newRemote() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	a.pushOverlay(newInputDialog("New remote", []string{
		"Name for the new remote. It can contain letters, numbers, spaces, _, -, . and +.",
	}, "", func(name string) (tea.Cmd, error) {
		if err := checkNewRemoteName(name); err != nil {
			return nil, err
		}
		a.chooseBackend(name)
		return nil, nil
	}))
	return nil
}

func (a *app) chooseBackend(name string) {
	var items []pickItem
	for _, ri := range backendTypes() {
		items = append(items, pickItem{label: ri.Name, detail: ri.Description, value: ri.Name})
	}
	a.pushOverlay(&pickerDialog{
		title: "Storage type for " + name,
		lines: []string{"Choose the type of storage. Type to filter, for example s3 or drive."},
		list:  newPickList(items, ""),
		onPick: func(it pickItem) tea.Cmd {
			w := newWizard(a, name, it.value, true)
			a.pushOverlay(w)
			return w.start()
		},
	})
}

func (a *app) editRemote() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	e, ok := a.selectedRemote()
	if !ok {
		return nil
	}
	w := newWizard(a, strings.TrimSuffix(e.name, ":"), e.remoteType, false)
	a.pushOverlay(w)
	return w.start()
}

func (a *app) deleteRemote() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	e, ok := a.selectedRemote()
	if !ok {
		return nil
	}
	name := strings.TrimSuffix(e.name, ":")
	a.pushOverlay(&confirmDialog{
		title:   "Delete remote",
		lines:   []string{fmt.Sprintf("Delete the remote %q (%s) from the config file?", name, e.remoteType), "The files on the remote are not touched."},
		yesText: "Delete remote",
		danger:  true,
		onYes: func() tea.Cmd {
			config.DeleteRemote(name)
			a.setStatus("Deleted remote " + name)
			return a.reloadRemotes()
		},
	})
	return nil
}

func (a *app) renameRemoteDialog() tea.Cmd {
	if !a.checkWritable() {
		return nil
	}
	e, ok := a.selectedRemote()
	if !ok {
		return nil
	}
	old := strings.TrimSuffix(e.name, ":")
	a.pushOverlay(newInputDialog("Rename remote", []string{
		"New name for the remote " + quote(old) + ".",
		"Other remotes that refer to it, such as crypt or union remotes, are not changed.",
	}, old, func(name string) (tea.Cmd, error) {
		if name == old {
			return nil, nil
		}
		if err := renameRemote(old, name); err != nil {
			return nil, err
		}
		a.panes[a.active].focusNext = name + ":"
		a.setStatus("Renamed remote " + old + " to " + name)
		return a.reloadRemotes(), nil
	}))
	return nil
}

// wizardMsg carries the next question from the config state machine
type wizardMsg struct {
	w   *wizard
	seq int
	out *fs.ConfigOut
	err error
}

type questionKind int

const (
	askText questionKind = iota
	askPassword
	askChoice
)

// wizard asks the questions of a backend to create or edit a remote
type wizard struct {
	a       *app
	name    string
	typ     string
	create  bool
	seq     int
	working bool
	cancel  context.CancelFunc
	authURL string
	steps   int
	err     string
	out     *fs.ConfigOut

	kind      questionKind
	input     textinput.Model
	list      *pickList
	generated bool   // the password in the input was generated
	note      string // shown under the question
	zs        []zone
}

func newWizard(a *app, name, typ string, create bool) *wizard {
	return &wizard{a: a, name: name, typ: typ, create: create}
}

func (w *wizard) busy() bool {
	return w.working
}

// start asks the first question
func (w *wizard) start() tea.Cmd {
	return w.step(func(ctx context.Context) (*fs.ConfigOut, error) {
		opt := config.UpdateRemoteOpt{NonInteractive: true, All: true}
		if w.create {
			return config.CreateRemote(ctx, w.name, w.typ, nil, opt)
		}
		return config.UpdateRemote(ctx, w.name, nil, opt)
	})
}

// answer sends the answer to the current question
func (w *wizard) answer(result string) tea.Cmd {
	state := w.out.State
	return w.step(func(ctx context.Context) (*fs.ConfigOut, error) {
		return config.UpdateRemote(ctx, w.name, nil, config.UpdateRemoteOpt{
			NonInteractive: true,
			Continue:       true,
			State:          state,
			Result:         result,
		})
	})
}

// step runs fn in the background because some steps, such as OAuth,
// wait for the user to do something in a browser
func (w *wizard) step(fn func(ctx context.Context) (*fs.ConfigOut, error)) tea.Cmd {
	w.seq++
	seq := w.seq
	ctx, cancel := context.WithCancel(w.a.ctx)
	w.cancel = cancel
	w.working = true
	w.authURL = ""
	return func() tea.Msg {
		out, err := fn(ctx)
		return wizardMsg{w: w, seq: seq, out: out, err: err}
	}
}

func (w *wizard) onStep(msg wizardMsg) (tea.Cmd, bool) {
	w.working = false
	w.cancel = nil
	if msg.err != nil {
		w.err = msg.err.Error()
		if w.out == nil {
			w.out = &fs.ConfigOut{}
		}
		return nil, false
	}
	out := msg.out
	if out == nil || out.State == "" {
		verb := "Saved"
		if w.create {
			verb = "Created"
		}
		w.a.setStatus(styleOK.Render(verb+" remote ") + w.name)
		w.a.panes[w.a.active].focusNext = w.name + ":"
		return w.a.reloadRemotes(), true
	}
	w.err = out.Error
	if out.Option == nil {
		// No question, so carry on with the result
		w.out = out
		return w.answer(out.Result), false
	}
	w.steps++
	w.out = out
	w.prepare(out.Option)
	return nil, false
}

// isYesNo reports whether o is a yes or no question
func isYesNo(o *fs.Option) bool {
	_, isBool := o.Default.(bool)
	return isBool
}

// prepare sets up the input for the question in o
func (w *wizard) prepare(o *fs.Option) {
	def := o.String()
	switch {
	case o.IsPassword:
		w.kind = askPassword
		w.input = newInput("> ", "")
		w.input.EchoMode = textinput.EchoPassword
		w.input.EchoCharacter = '•'
		if def != "" {
			w.input.Placeholder = "press enter to keep the current password"
		}
	case len(o.Examples) > 0 || isYesNo(o):
		w.kind = askChoice
		var items []pickItem
		if len(o.Examples) == 0 {
			items = []pickItem{{label: "Yes", value: "true"}, {label: "No", value: "false"}}
		}
		for _, ex := range o.Examples {
			label, detail := ex.Value, firstLine(ex.Help)
			if ex.Value == "true" && ex.Help == "Yes" || ex.Value == "false" && ex.Help == "No" {
				label, detail = ex.Help, ""
			}
			if label == "" {
				label = "(blank)"
			}
			items = append(items, pickItem{label: label, detail: detail, value: ex.Value})
		}
		w.list = newPickList(items, def)
		if !o.Exclusive {
			w.list.input.Placeholder = "type to filter or to enter your own value"
		}
	default:
		w.kind = askText
		w.input = newInput("> ", def)
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

// submit validates the input and sends the answer
func (w *wizard) submit() (tea.Cmd, error) {
	o := w.out.Option
	def := o.String()
	var result string
	switch w.kind {
	case askPassword:
		pw := w.input.Value()
		switch {
		case pw != "":
			var err error
			result, err = obscure.Obscure(pw)
			if err != nil {
				return nil, err
			}
		case def != "":
			// The current value is already obscured
			result = def
		case o.Required:
			return nil, errors.New("a password is required")
		}
	case askChoice:
		if it := w.list.selected(); it != nil {
			result = it.value
		} else if typed := strings.TrimSpace(w.list.input.Value()); typed != "" && !o.Exclusive {
			result = typed
		} else {
			return nil, errors.New("choose one of the values")
		}
	default:
		result = strings.TrimSpace(w.input.Value())
		if result == "" {
			result = def
		}
		if result == "" && o.Required {
			return nil, errors.New("a value is required")
		}
	}
	if result != "" && !o.IsPassword {
		v, err := configstruct.StringToInterface(o.Default, result)
		if err != nil {
			return nil, fmt.Errorf("invalid value: %w", err)
		}
		result = fmt.Sprint(v)
	}
	return w.answer(result), nil
}

// abandon stops the wizard. A remote that is not finished is removed.
func (w *wizard) abandon() {
	if w.cancel != nil {
		w.cancel()
	}
	if w.create {
		config.DeleteRemote(w.name)
		w.a.setStatus("Cancelled the new remote " + w.name)
	} else {
		w.a.setStatus("Stopped editing " + w.name + ". The answers given so far are saved.")
	}
}

// canClear reports whether the current question has a value that can
// be removed
func (w *wizard) canClear() bool {
	o := w.out.Option
	return !o.Required && o.String() != "" && (w.kind != askChoice || !o.Exclusive)
}

// clear answers the question with an empty value
func (w *wizard) clear() (tea.Cmd, error) {
	if !w.canClear() {
		return nil, errors.New("this value can't be cleared")
	}
	return w.answer(""), nil
}

// generate makes a random password for a password question
func (w *wizard) generate() error {
	if w.kind != askPassword {
		return errors.New("only passwords can be generated")
	}
	pw, err := config.Password(128)
	if err != nil {
		return err
	}
	w.input.SetValue(pw)
	w.input.CursorEnd()
	w.input.EchoMode = textinput.EchoNormal
	w.generated = true
	if clipboard.WriteAll(pw) == nil {
		w.note = "A new password is shown above and is on the clipboard. Keep a copy before you go on."
	} else {
		w.note = "A new password is shown above. Keep a copy before you go on."
	}
	return nil
}

// do runs an action and shows its error
func (w *wizard) do(fn func() (tea.Cmd, error)) (tea.Cmd, bool) {
	cmd, err := fn()
	if err != nil {
		w.err = err.Error()
		return nil, false
	}
	w.err, w.note = "", ""
	return cmd, false
}

func (w *wizard) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case wizardMsg:
		if msg.w != w || msg.seq != w.seq {
			return nil, false
		}
		w.generated, w.note = false, ""
		return w.onStep(msg)
	case tickMsg:
		if w.working {
			w.pollOAuth()
		}
		return nil, false
	case tea.KeyPressMsg:
		if msg.String() == "esc" {
			w.abandon()
			return a.reloadRemotes(), true
		}
		if w.working || w.out == nil || w.out.Option == nil {
			return nil, false
		}
		switch msg.String() {
		case "enter":
			return w.do(w.submit)
		case "ctrl+x":
			return w.do(w.clear)
		case "ctrl+g":
			return w.do(func() (tea.Cmd, error) { return nil, w.generate() })
		}
	}
	if w.working || w.out == nil || w.out.Option == nil {
		return nil, false
	}
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg:
		if w.kind == askChoice {
			return w.list.update(msg), false
		}
		var cmd tea.Cmd
		w.input, cmd = w.input.Update(msg)
		return cmd, false
	case tea.MouseWheelMsg:
		if w.kind == askChoice {
			return w.list.update(msg), false
		}
	}
	return nil, false
}

// pollOAuth finds the URL of a running OAuth flow
func (w *wizard) pollOAuth() {
	out, err := callRc(w.a.ctx, "config/oauthstatus", nil)
	if err != nil {
		return
	}
	if url, ok := out["authUrl"].(string); ok {
		w.authURL = url
	}
}

// markdownLink matches links in option help such as [text](/path/)
var markdownLink = regexp.MustCompile(`\[([^\]]+)\]\((/[^)]*)\)`)

func (w *wizard) view(a *app) string {
	width := dialogWidth(a, 90)
	inner := width - 4
	verb := "Edit"
	if w.create {
		verb = "New"
	}
	title := fmt.Sprintf("%s remote %q (%s)", verb, w.name, w.typ)
	var body []string
	w.zs = w.zs[:0]
	switch {
	case w.working && w.authURL != "":
		body = append(body,
			a.spinner.View()+" Waiting for you to log in using your browser.",
			"",
			"If the browser did not open, go to this address:",
		)
		for _, l := range wrap(w.authURL, inner) {
			body = append(body, styleKey.Render(l))
		}
	case w.working:
		body = append(body, a.spinner.View()+" working…")
	case w.out != nil && w.out.Option != nil:
		lines, listStart := w.question(inner, max(a.height-12, 8))
		if listStart >= 0 {
			for k := 0; listStart+k < len(lines) && w.list.offset+k < len(w.list.visible); k++ {
				i := w.list.offset + k
				w.zs = append(w.zs, zone{x: dialogX, y: dialogY + listStart + k, w: inner, act: func() (tea.Cmd, bool) {
					w.list.cursor = i
					return w.do(w.submit)
				}})
			}
		}
		body = append(body, lines...)
		if w.note != "" {
			body = append(body, "")
			for _, l := range wrap(w.note, inner) {
				body = append(body, styleWarn.Render(l))
			}
		}
		body = append(body, "", w.buttons(a, dialogY+len(body)+1))
	}
	if w.err != "" {
		body = append(body, "")
		for _, l := range wrap(w.err, inner) {
			body = append(body, styleError.Render(l))
		}
	}
	return dialogBox(title, body, width, styleBorderFocus)
}

// buttons draws the buttons of a question on screen row y of the dialog
func (w *wizard) buttons(a *app, y int) string {
	type button struct {
		label string
		act   func() (tea.Cmd, bool)
	}
	list := []button{{"Next", func() (tea.Cmd, bool) { return w.do(w.submit) }}}
	if w.kind == askPassword {
		list = append(list, button{"Generate ctrl+g", func() (tea.Cmd, bool) {
			return w.do(func() (tea.Cmd, error) { return nil, w.generate() })
		}})
	}
	if w.canClear() {
		list = append(list, button{"Clear ctrl+x", func() (tea.Cmd, bool) { return w.do(w.clear) }})
	}
	list = append(list, button{"Cancel", func() (tea.Cmd, bool) {
		w.abandon()
		return a.reloadRemotes(), true
	}})
	var line string
	for i, b := range list {
		st := styleButton
		if i == 0 {
			st = styleButtonFocus
		}
		r := st.Render(b.label)
		w.zs = append(w.zs, zone{x: dialogX + lipgloss.Width(line), y: y, w: lipgloss.Width(r), act: b.act})
		line += r + "  "
	}
	return line
}

func (w *wizard) zones() []zone { return w.zs }

// question draws the current question in at most height lines. It
// returns where the choices start in the lines, or -1.
func (w *wizard) question(width, height int) ([]string, int) {
	o := w.out.Option
	name := styleTitle.Render(o.Name)
	if o.Required {
		name += styleDim.Render(" (required)")
	}
	if o.Advanced {
		name += styleDim.Render(" (advanced)")
	}
	help := markdownLink.ReplaceAllString(strings.TrimSpace(o.Help), "$1 (https://rclone.org$2)")
	helpLines := wrap(strings.ReplaceAll(help, "\n\n", "\n"), width)

	var input []string
	switch w.kind {
	case askChoice:
		rows := min(len(w.list.items), max(height-len(helpLines)-4, 3))
		input = w.list.view(width, rows)
	default:
		w.input.SetWidth(width - 3)
		input = []string{w.input.View()}
		if def := o.String(); def != "" && w.kind == askText {
			input = append(input, styleDim.Render("current: "+def))
		}
	}
	room := height - len(input) - 3
	if len(helpLines) > room {
		helpLines = append(helpLines[:max(room-1, 1)], styleDim.Render("…"))
	}
	lines := []string{styleDim.Render(fmt.Sprintf("Question %d", w.steps)) + "  " + name}
	lines = append(lines, helpLines...)
	lines = append(lines, "")
	listStart := -1
	if w.kind == askChoice {
		// The first line of the list is the filter
		listStart = len(lines) + 1
	}
	return append(lines, input...), listStart
}

var (
	hintAnswer   = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "answer"))
	hintGenerate = key.NewBinding(key.WithKeys("ctrl+g"), key.WithHelp("ctrl+g", "generate"))
	hintClear    = key.NewBinding(key.WithKeys("ctrl+x"), key.WithHelp("ctrl+x", "clear"))
)

func (w *wizard) hints() []key.Binding {
	var out []key.Binding
	if w.kind == askChoice {
		out = append(out, hintChoose, hintType)
	}
	out = append(out, hintAnswer)
	if w.out != nil && w.out.Option != nil {
		if w.kind == askPassword {
			out = append(out, hintGenerate)
		}
		if w.canClear() {
			out = append(out, hintClear)
		}
	}
	return append(out, hintEsc)
}
