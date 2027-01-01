//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
)

const (
	tickInterval   = 500 * time.Millisecond
	statusDuration = 8 * time.Second
	doubleClick    = 400 * time.Millisecond
)

// tickMsg drives the job progress and the log window
type tickMsg time.Time

// listedMsg carries a directory listing
type listedMsg struct {
	pane    int
	seq     int
	loc     location
	entries []entry
	err     error
	at      time.Time
}

// searchMsg carries the matches so far of a running search
type searchMsg struct {
	pane    int
	seq     int
	loc     location
	found   []entry
	scanned int
}

type cacheEntry struct {
	entries []entry
	at      time.Time
}

// app is the root Bubble Tea model
type app struct {
	ctx           context.Context
	send          func(tea.Msg)
	width, height int

	panes  [2]*pane
	active int
	zoom   bool

	overlays []overlay
	jobs     []*job
	logs     *logBuffer
	cache    map[location]cacheEntry

	spinner  spinner.Model
	spinning bool
	ticking  bool
	help     help.Model

	status    string
	statusAt  time.Time
	statusErr bool

	readOnly bool
	theme    string // auto, dark or light
	bwlimit  string
	quitting bool
	services []*service

	lastClick     time.Time
	lastClickPane int
	lastClickRow  int

	menuX     []int              // screen column of each menu title
	rects     map[overlay][2]int // top left corner of each overlay on screen
	copyOpts  *[optCount]bool    // copy dialog options to start with
	free      map[string]string  // free space by remote root
	freeAsked map[string]bool
	timeAsked map[string]bool // entries whose time is being read
}

// timesMsg carries modification times read after the listing
type timesMsg struct {
	loc   location
	times map[string]time.Time
}

// freeMsg carries the free space of a remote
type freeMsg struct {
	root, text string
}

func newApp(ctx context.Context, left, right location) *app {
	a := &app{
		ctx:       ctx,
		send:      func(tea.Msg) {},
		panes:     [2]*pane{newPane(left), newPane(right)},
		logs:      &logBuffer{},
		cache:     map[location]cacheEntry{},
		free:      map[string]string{},
		freeAsked: map[string]bool{},
		timeAsked: map[string]bool{},
		spinner:   spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		help:      newHelp(),
		theme:     "auto",
	}
	return a
}

// Init starts listing both panes
func (a *app) Init() tea.Cmd {
	return tea.Batch(a.load(0, false), a.load(1, false), a.keepAlive(), tea.RequestBackgroundColor)
}

// Update handles a message
func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := a.handle(msg)
	return a, tea.Batch(cmd, a.keepAlive(), a.fetchTimes())
}

func (a *app) handle(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		a.help.SetWidth(msg.Width)
		return nil
	case tickMsg:
		a.ticking = false
		a.pollJobs()
		if a.status != "" && time.Since(a.statusAt) > statusDuration {
			a.status = ""
		}
		return a.broadcast(msg)
	case spinner.TickMsg:
		a.spinning = false
		if !a.needsSpinner() {
			return nil
		}
		a.spinning = true
		var cmd tea.Cmd
		a.spinner, cmd = a.spinner.Update(msg)
		return cmd
	case listedMsg:
		return a.onListed(msg)
	case searchMsg:
		p := a.panes[msg.pane]
		if msg.seq == p.seq && p.loc == msg.loc && p.loading {
			p.scanned = msg.scanned
			// A search that is run again keeps the old results until it ends
			if p.listedAt.IsZero() {
				p.setEntries(msg.found, time.Time{})
			}
		}
		return nil
	case freeMsg:
		a.free[msg.root] = msg.text
		return nil
	case timesMsg:
		a.setTimes(msg)
		return nil
	case tea.BackgroundColorMsg:
		if a.theme == "auto" {
			applyTheme(msg.IsDark())
			a.help = newHelp()
		}
		return nil
	case jobDoneMsg:
		return tea.Batch(a.onJobDone(msg.j), a.broadcast(msg))
	case ncduDoneMsg:
		if msg.err != nil {
			a.setError(msg.err)
		}
		return a.invalidate(msg.loc)
	case tea.KeyPressMsg:
		return a.onKey(msg)
	case tea.PasteMsg:
		if len(a.overlays) > 0 {
			return a.toTop(msg)
		}
		if p := a.panes[a.active]; p.filtering {
			p.filterInput, _ = p.filterInput.Update(msg)
			a.setFilter(p, p.filterInput.Value())
		}
		return nil
	case tea.MouseClickMsg:
		return a.onClick(tea.Mouse(msg))
	case tea.MouseWheelMsg:
		return a.onWheel(tea.Mouse(msg), msg)
	}
	return a.broadcast(msg)
}

// keepAlive starts the timers that are needed and not running
func (a *app) keepAlive() tea.Cmd {
	var cmds []tea.Cmd
	if !a.ticking && a.needsTick() {
		a.ticking = true
		cmds = append(cmds, tea.Tick(tickInterval, func(t time.Time) tea.Msg { return tickMsg(t) }))
	}
	if !a.spinning && a.needsSpinner() {
		a.spinning = true
		cmds = append(cmds, a.spinner.Tick)
	}
	return tea.Batch(cmds...)
}

func (a *app) needsTick() bool {
	return a.runningJobs() > 0 || len(a.overlays) > 0 || a.status != ""
}

func (a *app) needsSpinner() bool {
	if a.runningJobs() > 0 {
		return true
	}
	for _, p := range a.panes {
		if p.loading {
			return true
		}
	}
	for _, o := range a.overlays {
		if b, ok := o.(interface{ busy() bool }); ok && b.busy() {
			return true
		}
		if t, ok := o.(*textDialog); ok && t.loading {
			return true
		}
	}
	return false
}

// startTicking makes sure the timers run
func (a *app) startTicking() tea.Cmd {
	return a.keepAlive()
}

// broadcast sends msg to every overlay
func (a *app) broadcast(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, o := range append([]overlay(nil), a.overlays...) {
		cmd, done := o.update(a, msg)
		cmds = append(cmds, cmd)
		if done {
			a.removeOverlay(o)
		}
	}
	return tea.Batch(cmds...)
}

// toTop sends msg to the top overlay
func (a *app) toTop(msg tea.Msg) tea.Cmd {
	top := a.overlays[len(a.overlays)-1]
	cmd, done := top.update(a, msg)
	if done {
		a.removeOverlay(top)
	}
	return cmd
}

func (a *app) pushOverlay(o overlay) {
	a.overlays = append(a.overlays, o)
}

func (a *app) removeOverlay(o overlay) {
	for i := range a.overlays {
		if a.overlays[i] == o {
			a.overlays = append(a.overlays[:i], a.overlays[i+1:]...)
			return
		}
	}
}

func (a *app) setStatus(s string) {
	a.status = s
	a.statusAt = time.Now()
	a.statusErr = false
}

func (a *app) setError(err error) {
	a.status = styleError.Render("Error: " + err.Error())
	a.statusAt = time.Now()
	a.statusErr = true
}

// navigate shows loc in pane i
func (a *app) navigate(i int, loc location) tea.Cmd {
	a.panes[i].setLocation(loc)
	return a.load(i, false)
}

// load lists the directory of pane i, from the cache if allowed
func (a *app) load(i int, force bool) tea.Cmd {
	return tea.Batch(a.list(i, force), a.fetchFree(a.panes[i].loc))
}

// fetchTimes reads the missing modification times of the rows on screen
func (a *app) fetchTimes() tea.Cmd {
	var cmds []tea.Cmd
	for _, p := range a.panes {
		if p.loading || p.loc.isRemotes() {
			continue
		}
		var want []entry
		end := min(p.offset+p.rows, p.rowCount())
		for row := p.offset; row < end; row++ {
			e := p.entryAt(row)
			if e == nil || !e.lazyTime {
				continue
			}
			id := p.loc.String() + "\x00" + e.name
			if a.timeAsked[id] {
				continue
			}
			a.timeAsked[id] = true
			want = append(want, *e)
		}
		if len(want) == 0 {
			continue
		}
		ctx, loc := a.ctx, p.loc
		cmds = append(cmds, func() tea.Msg {
			return timesMsg{loc: loc, times: readModTimes(ctx, want)}
		})
	}
	return tea.Batch(cmds...)
}

// setTimes stores modification times in the panes and the cache
func (a *app) setTimes(msg timesMsg) {
	apply := func(entries []entry) {
		for i := range entries {
			if t, ok := msg.times[entries[i].name]; ok {
				entries[i].modTime = t
				entries[i].lazyTime = false
			}
		}
	}
	for _, p := range a.panes {
		if p.loc == msg.loc {
			apply(p.entries)
		}
	}
	if c, ok := a.cache[msg.loc]; ok {
		apply(c.entries)
	}
	for name := range msg.times {
		delete(a.timeAsked, msg.loc.String()+"\x00"+name)
	}
}

// fetchFree finds the free space of the remote of loc once
func (a *app) fetchFree(loc location) tea.Cmd {
	if loc.isRemotes() || a.freeAsked[loc.root] {
		return nil
	}
	a.freeAsked[loc.root] = true
	ctx := a.ctx
	return func() tea.Msg {
		return freeMsg{root: loc.root, text: freeSpace(ctx, loc)}
	}
}

// list lists the directory of pane i, from the cache if allowed
func (a *app) list(i int, force bool) tea.Cmd {
	p := a.panes[i]
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	if p.loc.isRemotes() {
		p.loading = false
		p.setEntries(listRemotes(), time.Time{})
		return nil
	}
	if c, ok := a.cache[p.loc]; ok && !force {
		p.loading = false
		p.setEntries(c.entries, c.at)
		return nil
	}
	p.seq++
	seq, loc := p.seq, p.loc
	ctx, cancel := context.WithCancel(a.ctx)
	p.cancel = cancel
	p.loading = true
	p.loadErr = nil
	p.scanned = 0
	send := a.send
	return func() tea.Msg {
		var entries []entry
		var err error
		if loc.search != "" {
			entries, err = searchDir(ctx, loc, func(found []entry, scanned int) {
				send(searchMsg{pane: i, seq: seq, loc: loc, found: found, scanned: scanned})
			})
		} else {
			entries, err = listDir(ctx, loc)
		}
		return listedMsg{pane: i, seq: seq, loc: loc, entries: entries, err: err, at: time.Now()}
	}
}

func (a *app) onListed(msg listedMsg) tea.Cmd {
	if msg.err == nil {
		a.cache[msg.loc] = cacheEntry{entries: msg.entries, at: msg.at}
	}
	p := a.panes[msg.pane]
	if msg.seq == p.seq && p.loc == msg.loc {
		p.loading = false
		p.cancel = nil
		switch {
		case errors.Is(msg.err, context.Canceled):
		case errors.Is(msg.err, fs.ErrorDirNotFound):
			p.entries = nil
			p.loadErr = fmt.Errorf("directory not found")
		case msg.err != nil && msg.loc.search != "" && len(msg.entries) > 0:
			// Some directories could not be read
			p.setEntries(msg.entries, msg.at)
			a.setError(fmt.Errorf("search incomplete: %w", msg.err))
		case msg.err != nil:
			p.entries = nil
			p.loadErr = msg.err
		default:
			p.setEntries(msg.entries, msg.at)
		}
	}
	if o := a.panes[1-msg.pane]; msg.err == nil && o.loc == msg.loc && !o.loading {
		o.setEntries(msg.entries, msg.at)
	}
	return nil
}

// invalidate forgets the listings inside loc and lists the panes
// that show them again
func (a *app) invalidate(loc location) tea.Cmd {
	for k := range a.cache {
		if loc.contains(k) {
			delete(a.cache, k)
		}
	}
	delete(a.freeAsked, loc.root)
	var cmds []tea.Cmd
	for i, p := range a.panes {
		if loc.contains(p.loc) || (loc.isRemotes() && p.loc.isRemotes()) {
			cmds = append(cmds, a.load(i, true))
		}
	}
	return tea.Batch(cmds...)
}

func (a *app) setFilter(p *pane, value string) {
	name := ""
	if e := p.current(); e != nil {
		name = e.name
	}
	p.filter = value
	p.applySortFilter(name)
}

func (a *app) onKey(msg tea.KeyPressMsg) tea.Cmd {
	if msg.String() == "ctrl+c" {
		return a.quit()
	}
	if len(a.overlays) > 0 {
		return a.toTop(msg)
	}
	p := a.panes[a.active]
	if p.filtering {
		return a.filterKey(p, msg)
	}
	if k := msg.String(); len(k) == 1 && strings.Contains(fkeyDigits, k) {
		return a.onKey(fkey(strings.Index(fkeyDigits, k)))
	}
	if i, ok := menuForKey(msg.String()); ok {
		a.pushOverlay(newMenuDialog(i))
		return nil
	}
	inRemotes := p.loc.isRemotes()
	switch {
	case key.Matches(msg, keys.Quit):
		return a.quit()
	case key.Matches(msg, keys.Cancel):
		return a.escape(p)
	case key.Matches(msg, keys.Up):
		p.move(-1)
	case key.Matches(msg, keys.Down):
		p.move(1)
	case key.Matches(msg, keys.PageUp):
		p.move(-p.rows)
	case key.Matches(msg, keys.PageDown):
		p.move(p.rows)
	case key.Matches(msg, keys.Top):
		p.moveTo(0)
	case key.Matches(msg, keys.Bottom):
		p.moveTo(p.rowCount() - 1)
	case key.Matches(msg, keys.Open):
		return a.open()
	case key.Matches(msg, keys.Parent):
		if !inRemotes {
			return a.navigate(a.active, p.up())
		}
	case key.Matches(msg, keys.SwitchPane):
		a.active = 1 - a.active
	case key.Matches(msg, keys.GoTo):
		return a.goTo()
	case key.Matches(msg, keys.Mark):
		p.toggleMark()
		p.move(1)
	case key.Matches(msg, keys.Visual):
		if p.visualAnchor >= 0 {
			p.endVisual()
		} else {
			p.visualAnchor = p.cursor
		}
	case key.Matches(msg, keys.Invert):
		p.invertMarks()
	case key.Matches(msg, keys.MarkAll):
		p.markAll()
	case inRemotes && key.Matches(msg, keys.NewRemote):
		return a.newRemote()
	case inRemotes && key.Matches(msg, keys.EditRemote):
		return a.editRemote()
	case inRemotes && key.Matches(msg, keys.Delete):
		return a.deleteRemote()
	case inRemotes && key.Matches(msg, keys.Rename):
		return a.renameRemoteDialog()
	case key.Matches(msg, keys.Copy):
		return a.transfer(false)
	case key.Matches(msg, keys.Move):
		return a.transfer(true)
	case key.Matches(msg, keys.Rename):
		return a.rename()
	case key.Matches(msg, keys.Mkdir):
		return a.mkdir()
	case key.Matches(msg, keys.Delete):
		return a.deleteSelection()
	case key.Matches(msg, keys.Sync):
		return a.sync()
	case key.Matches(msg, keys.Info):
		return a.info()
	case key.Matches(msg, keys.View):
		return a.preview()
	case key.Matches(msg, keys.Yank):
		return a.yank()
	case key.Matches(msg, keys.Filter):
		p.filtering = true
		p.filterInput = newInput("/", p.filter)
	case key.Matches(msg, keys.Find):
		return a.find()
	case key.Matches(msg, keys.Sort):
		return a.sortMenu()
	case key.Matches(msg, keys.Zoom):
		a.zoom = !a.zoom
	case key.Matches(msg, keys.Refresh):
		return a.load(a.active, true)
	case key.Matches(msg, keys.Jobs):
		a.pushOverlay(&jobsDialog{})
	case key.Matches(msg, keys.Logs):
		a.pushOverlay(newLogDialog(a))
	case key.Matches(msg, keys.Palette):
		a.pushOverlay(a.palette())
	case key.Matches(msg, keys.Menu):
		a.pushOverlay(newMenuDialog(map[int]int{0: 0, 1: len(menuDefs()) - 1}[a.active]))
	case key.Matches(msg, keys.Help):
		a.pushOverlay(newHelpDialog())
	}
	return nil
}

func (a *app) filterKey(p *pane, msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		p.filtering = false
		a.setFilter(p, "")
	case "enter":
		p.filtering = false
	case "up":
		p.move(-1)
	case "down":
		p.move(1)
	default:
		p.filterInput, _ = p.filterInput.Update(msg)
		a.setFilter(p, p.filterInput.Value())
	}
	return nil
}

// escape cancels the most recent thing in the pane
func (a *app) escape(p *pane) tea.Cmd {
	switch {
	case p.loading:
		if p.cancel != nil {
			p.cancel()
			p.cancel = nil
		}
		p.loading = false
		if p.loc.search != "" {
			a.setStatus("Search stopped")
		} else {
			a.setStatus("Listing cancelled")
		}
		if p.prev != p.loc && len(p.entries) == 0 {
			return a.navigate(a.active, p.prev)
		}
	case p.visualAnchor >= 0:
		p.visualAnchor = -1
	case len(p.marks) > 0:
		p.marks = map[string]bool{}
	case p.filter != "":
		a.setFilter(p, "")
	}
	return nil
}

// open enters the directory or remote under the cursor, or views a file
func (a *app) open() tea.Cmd {
	p := a.panes[a.active]
	e := p.current()
	switch {
	case e == nil && p.hasParentRow() && p.cursor == 0:
		return a.navigate(a.active, p.up())
	case e == nil:
		return nil
	case e.remoteType != "":
		return a.navigate(a.active, e.target)
	case e.isDir:
		from, dir := p.loc, p.loc.child(e.name)
		cmd := a.navigate(a.active, dir)
		if from.search != "" {
			p.results, p.resultDir = from, dir
		}
		return cmd
	}
	return a.preview()
}

func (a *app) quit() tea.Cmd {
	n := a.runningJobs()
	if n == 0 || a.quitting {
		a.cancelAll()
		return tea.Quit
	}
	a.quitting = true
	a.pushOverlay(&confirmDialog{
		title:   "Quit",
		lines:   []string{plural(n, "job") + " still running. Quit and cancel them?"},
		yesText: "Quit",
		danger:  true,
		onYes: func() tea.Cmd {
			a.cancelAll()
			return tea.Quit
		},
	})
	return nil
}

// cancelAll stops all the running jobs
func (a *app) cancelAll() {
	for _, j := range a.jobs {
		if !j.finished {
			j.cancelled = true
			j.rc.Stop()
		}
	}
}

// paneAt returns the pane and row under the screen cell x, y
func (a *app) paneAt(x, y int) (int, int, bool) {
	i := a.active
	if !a.zoom {
		i = 0
		if x >= a.width/2 {
			i = 1
		}
	}
	p := a.panes[i]
	// The list starts below the menu bar, the border and the header
	row := y - 3 + p.offset
	if y < 3 || y >= 3+p.rows || row >= p.rowCount() {
		return i, -1, true
	}
	return i, row, true
}

func (a *app) onClick(m tea.Mouse) tea.Cmd {
	if m.Button != tea.MouseLeft {
		return nil
	}
	if m.Y == 0 {
		for i, x := range a.menuX {
			if m.X >= x && m.X < x+len(menuDefs()[i].title)+2 {
				for _, o := range a.overlays {
					if _, ok := o.(*menuDialog); ok {
						a.removeOverlay(o)
					}
				}
				a.pushOverlay(newMenuDialog(i))
			}
		}
		return nil
	}
	if len(a.overlays) > 0 {
		return a.clickOverlay(m)
	}
	if m.Y == a.height-1 {
		p := a.panes[a.active]
		if i := m.X / max(a.width/10, 1); i < 10 && !p.filtering && !p.loading {
			return a.onKey(fkey(i))
		}
		return nil
	}
	i, row, ok := a.paneAt(m.X, m.Y)
	if !ok {
		return nil
	}
	a.active = i
	if row < 0 {
		return nil
	}
	p := a.panes[i]
	p.moveTo(row)
	isDouble := time.Since(a.lastClick) < doubleClick && a.lastClickPane == i && a.lastClickRow == row
	a.lastClick, a.lastClickPane, a.lastClickRow = time.Now(), i, row
	if isDouble {
		a.lastClick = time.Time{}
		return a.open()
	}
	return nil
}

// clickOverlay runs the area of the top overlay under the mouse. A
// click outside an open menu closes it.
func (a *app) clickOverlay(m tea.Mouse) tea.Cmd {
	top := a.overlays[len(a.overlays)-1]
	corner, ok := a.rects[top]
	if !ok {
		return nil
	}
	x, y := m.X-corner[0], m.Y-corner[1]
	if z, ok := top.(zoner); ok {
		for _, zn := range z.zones() {
			if y == zn.y && x >= zn.x && x < zn.x+zn.w {
				cmd, done := zn.act()
				if done {
					a.removeOverlay(top)
				}
				return cmd
			}
		}
	}
	if _, isMenu := top.(*menuDialog); isMenu {
		a.removeOverlay(top)
	}
	return nil
}

func (a *app) onWheel(m tea.Mouse, msg tea.Msg) tea.Cmd {
	if len(a.overlays) > 0 {
		return a.toTop(msg)
	}
	i, _, _ := a.paneAt(m.X, m.Y)
	switch m.Button {
	case tea.MouseWheelUp:
		a.panes[i].move(-3)
	case tea.MouseWheelDown:
		a.panes[i].move(3)
	}
	return nil
}

// View draws the screen
func (a *app) View() tea.View {
	v := tea.NewView(a.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "rclone tui"
	return v
}

func (a *app) render() string {
	if a.width < 20 || a.height < 8 {
		return "The terminal is too small for rclone tui"
	}
	spin := a.spinner.View()
	bodyHeight := a.height - 3
	free := func(p *pane) string {
		if p.loc.isRemotes() {
			return ""
		}
		return a.free[p.loc.root]
	}
	var body string
	if a.zoom {
		p := a.panes[a.active]
		body = p.view(a.width, bodyHeight, true, spin, free(p))
	} else {
		w := a.width / 2
		left := a.panes[0].view(w, bodyHeight, a.active == 0, spin, free(a.panes[0]))
		right := a.panes[1].view(a.width-w, bodyHeight, a.active == 1, spin, free(a.panes[1]))
		body = lipgloss.JoinHorizontal(lipgloss.Top, left, right)
	}
	screen := a.menuBar() + "\n" + body + "\n" + a.statusLine() + "\n" + a.bottomLine()
	if len(a.overlays) == 0 {
		return screen
	}
	layers := []*lipgloss.Layer{lipgloss.NewLayer(screen)}
	a.rects = map[overlay][2]int{}
	for z, o := range a.overlays {
		s := o.view(a)
		w, h := lipgloss.Width(s), lipgloss.Height(s)
		x := max((a.width-w)/2, 0)
		y := max(min((a.height-h)/2, a.height-1-h), 1)
		if p, ok := o.(interface{ pos(*app) (int, int) }); ok {
			x, y = p.pos(a)
		}
		a.rects[o] = [2]int{x, y}
		layers = append(layers, lipgloss.NewLayer(s).X(x).Y(y).Z(z+1))
	}
	return lipgloss.NewCompositor(layers...).Render()
}

func (a *app) filtersActive() bool {
	return !filter.GetConfig(a.ctx).InActive()
}

// statusLine shows a message, the newest job, or where the active pane is
func (a *app) statusLine() string {
	if a.status != "" {
		return fit(" "+a.status, a.width)
	}
	if line := a.jobLine(a.width); line != "" {
		return line
	}
	p := a.panes[a.active]
	return fit(" "+styleKey.Render(p.loc.String())+styleDim.Render(" · tab other pane · F9 menu · : commands · ? help"), a.width)
}

// bottomLine shows the function keys, or the keys of an open window
func (a *app) bottomLine() string {
	p := a.panes[a.active]
	var bindings []key.Binding
	switch {
	case len(a.overlays) > 0:
		bindings = a.overlays[len(a.overlays)-1].hints()
	case p.filtering:
		bindings = []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "keep filter")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear filter")),
		}
	case p.loading:
		bindings = []key.Binding{key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel listing")), keys.SwitchPane, keys.Palette, keys.Help, keys.Quit}
	default:
		return a.fkeyBar()
	}
	for i, b := range bindings {
		bindings[i] = short(b)
	}
	return " " + a.help.ShortHelpView(bindings)
}

// fkeyDigits are the number keys that stand in for F1 to F10
const fkeyDigits = "1234567890"

// fkey makes a press of the function key at index i, where 0 is F1
func fkey(i int) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: tea.KeyF1 + rune(i)}
}

// fkeyBar shows what the function keys do in the active pane
func (a *app) fkeyBar() string {
	labels := []string{"Help", "Rename", "View", "Info", "Copy", "Move", "Mkdir", "Delete", "Menu", "Quit"}
	if a.panes[a.active].loc.isRemotes() {
		labels = []string{"Help", "Rename", "", "Info", "", "", "New", "Delete", "Menu", "Quit"}
	}
	slot := a.width / len(labels)
	label := lipgloss.NewStyle().Foreground(lipgloss.Color(pal.subtext))
	var sb strings.Builder
	for i, l := range labels {
		n := fmt.Sprint(i + 1)
		sb.WriteString(" " + styleKey.Render(n) + " " + label.Render(fit(l, slot-len(n)-2)))
	}
	return fit(sb.String(), a.width)
}

// short drops the extra keys from the help of b, so "c/F5" becomes "c"
func short(b key.Binding) key.Binding {
	h := b.Help()
	k, _, _ := strings.Cut(h.Key, "/")
	if k == "" || k == "↑" || k == "↓" || h.Key == "↑↓/pgup/pgdn" {
		k = h.Key
	}
	return key.NewBinding(key.WithKeys(b.Keys()...), key.WithHelp(k, h.Desc))
}
