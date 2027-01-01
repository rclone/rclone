//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"fmt"
	"image/color"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type sortKey int

const (
	sortName sortKey = iota
	sortSize
	sortTime
)

func (k sortKey) String() string {
	return [...]string{"name", "size", "modified"}[k]
}

// pane is one side of the browser
type pane struct {
	loc     location
	prev    location // where to go back to if a listing is cancelled
	entries []entry  // sorted
	visible []int    // indexes into entries after filtering
	cursor  int      // index into visible
	offset  int      // first visible row on screen
	rows    int      // rows on screen, set when drawn

	marks        map[string]bool // by entry name
	visualAnchor int             // start of a visual range, or -1

	filter      string
	filterErr   error
	filtering   bool
	filterInput textinput.Model

	sortBy  sortKey
	reverse bool

	loading  bool
	loadErr  error
	listedAt time.Time
	seq      int
	cancel   context.CancelFunc
	scanned  int // items a running search has looked at

	// results are the search results that resultDir was opened from.
	// ".." in resultDir goes back to them.
	results, resultDir location

	// cursor position to restore when coming back to a directory
	cursorMemory map[location]string
	// focusNext puts the cursor on this name after the next listing
	focusNext string
}

func newPane(loc location) *pane {
	return &pane{
		loc:          loc,
		marks:        map[string]bool{},
		visualAnchor: -1,
		cursorMemory: map[location]string{},
		rows:         10,
	}
}

// hasParentRow reports whether the first row is ".."
func (p *pane) hasParentRow() bool {
	return !p.loc.isRemotes()
}

// rowCount is the number of rows including ".."
func (p *pane) rowCount() int {
	n := len(p.visible)
	if p.hasParentRow() {
		n++
	}
	return n
}

// entryAt returns the entry on row i or nil for ".."
func (p *pane) entryAt(i int) *entry {
	if p.hasParentRow() {
		i--
	}
	if i < 0 || i >= len(p.visible) {
		return nil
	}
	return &p.entries[p.visible[i]]
}

// current returns the entry under the cursor, or nil
func (p *pane) current() *entry {
	return p.entryAt(p.cursor)
}

// setEntries replaces the listing and keeps the cursor on the same name
func (p *pane) setEntries(entries []entry, listedAt time.Time) {
	name := p.focusNext
	p.focusNext = ""
	if name == "" {
		if e := p.current(); e != nil {
			name = e.name
		} else if remembered, ok := p.cursorMemory[p.loc]; ok {
			name = remembered
		}
	}
	// Each pane sorts its own copy
	p.entries = append([]entry(nil), entries...)
	p.listedAt = listedAt
	p.loadErr = nil
	for n := range p.marks {
		if p.index(n) < 0 {
			delete(p.marks, n)
		}
	}
	p.applySortFilter(name)
}

func (p *pane) index(name string) int {
	for i := range p.entries {
		if p.entries[i].name == name {
			return i
		}
	}
	return -1
}

// applySortFilter sorts and filters the entries and puts the cursor on name
func (p *pane) applySortFilter(name string) {
	if !p.loc.isRemotes() {
		sort.SliceStable(p.entries, func(i, j int) bool {
			a, b := &p.entries[i], &p.entries[j]
			if a.isDir != b.isDir {
				return a.isDir
			}
			less := false
			switch p.sortBy {
			case sortSize:
				if a.size == b.size {
					return a.name < b.name
				}
				// Biggest first, like ncdu
				less = a.size > b.size
			case sortTime:
				if a.modTime.Equal(b.modTime) {
					return a.name < b.name
				}
				// Newest first
				less = a.modTime.After(b.modTime)
			default:
				less = strings.ToLower(a.name) < strings.ToLower(b.name)
			}
			if p.reverse {
				return !less
			}
			return less
		})
	}
	p.visible = p.visible[:0]
	match, err := compileFilter(p.filter)
	p.filterErr = err
	for i := range p.entries {
		if err != nil || match(p.entries[i].name) {
			p.visible = append(p.visible, i)
		}
	}
	p.cursor = 0
	if p.hasParentRow() && len(p.visible) > 0 {
		p.cursor = 1
	}
	if name != "" {
		for row := 0; row < p.rowCount(); row++ {
			if e := p.entryAt(row); e != nil && e.name == name {
				p.cursor = row
				break
			}
		}
	}
	p.clampCursor()
}

// compileFilter makes a matcher for the filter text. Plain text matches
// part of a name. Text with * ? or [ is a glob, ~ starts a regular
// expression and ! inverts the match. Case is ignored.
func compileFilter(text string) (func(name string) bool, error) {
	invert := strings.HasPrefix(text, "!")
	text = strings.TrimPrefix(text, "!")
	var match func(string) bool
	switch {
	case text == "":
		match = func(string) bool { return true }
	case strings.HasPrefix(text, "~"):
		re, err := regexp.Compile("(?i)" + text[1:])
		if err != nil {
			return nil, err
		}
		match = re.MatchString
	case strings.ContainsAny(text, "*?["):
		glob := strings.ToLower(text)
		if _, err := path.Match(glob, ""); err != nil {
			return nil, err
		}
		match = func(name string) bool {
			ok, _ := path.Match(glob, strings.ToLower(name))
			return ok
		}
	default:
		lower := strings.ToLower(text)
		match = func(name string) bool { return strings.Contains(strings.ToLower(name), lower) }
	}
	if invert {
		return func(name string) bool { return !match(name) }, nil
	}
	return match, nil
}

func (p *pane) clampCursor() {
	n := p.rowCount()
	if p.cursor >= n {
		p.cursor = n - 1
	}
	if p.cursor < 0 {
		p.cursor = 0
	}
	if p.rows < 1 {
		p.rows = 1
	}
	if p.cursor < p.offset {
		p.offset = p.cursor
	}
	if p.cursor >= p.offset+p.rows {
		p.offset = p.cursor - p.rows + 1
	}
	if maxOffset := max(n-p.rows, 0); p.offset > maxOffset {
		p.offset = maxOffset
	}
}

func (p *pane) move(delta int) {
	p.cursor += delta
	p.clampCursor()
}

func (p *pane) moveTo(row int) {
	p.cursor = row
	p.clampCursor()
}

// toggleMark marks or unmarks the entry under the cursor
func (p *pane) toggleMark() {
	e := p.current()
	if e == nil {
		return
	}
	if p.marks[e.name] {
		delete(p.marks, e.name)
	} else {
		p.marks[e.name] = true
	}
}

func (p *pane) invertMarks() {
	for _, i := range p.visible {
		name := p.entries[i].name
		if p.marks[name] {
			delete(p.marks, name)
		} else {
			p.marks[name] = true
		}
	}
}

func (p *pane) markAll() {
	for _, i := range p.visible {
		p.marks[p.entries[i].name] = true
	}
}

// inVisual reports whether row is inside the visual range
func (p *pane) inVisual(row int) bool {
	if p.visualAnchor < 0 {
		return false
	}
	lo, hi := min(p.visualAnchor, p.cursor), max(p.visualAnchor, p.cursor)
	return row >= lo && row <= hi
}

// endVisual turns the visual range into marks
func (p *pane) endVisual() {
	if p.visualAnchor < 0 {
		return
	}
	for row := 0; row < p.rowCount(); row++ {
		if e := p.entryAt(row); e != nil && p.inVisual(row) {
			p.marks[e.name] = true
		}
	}
	p.visualAnchor = -1
}

// selection returns the marked entries, or the entry under the cursor
func (p *pane) selection() []entry {
	p.endVisual()
	var out []entry
	for i := range p.entries {
		if p.marks[p.entries[i].name] {
			out = append(out, p.entries[i])
		}
	}
	if len(out) == 0 {
		if e := p.current(); e != nil {
			out = append(out, *e)
		}
	}
	return out
}

// up returns where ".." leads
func (p *pane) up() location {
	if p.loc == p.resultDir {
		return p.results
	}
	return p.loc.parent()
}

// setLocation moves the pane to loc and clears the per directory state
func (p *pane) setLocation(loc location) {
	if e := p.current(); e != nil {
		p.cursorMemory[p.loc] = e.name
	}
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.prev = p.loc
	// Coming back up puts the cursor on the directory we left. In
	// search results the names are paths.
	if loc.contains(p.loc) && loc.dir != p.loc.dir && !loc.isRemotes() {
		rest := strings.TrimPrefix(strings.TrimPrefix(p.loc.dir, loc.dir), "/")
		if loc.search == "" {
			rest = strings.SplitN(rest, "/", 2)[0]
		}
		p.cursorMemory[loc] = rest
	} else if loc.isRemotes() && !p.loc.isRemotes() && p.loc.dir == "" {
		p.cursorMemory[loc] = strings.TrimSuffix(p.loc.root, ":") + ":"
	}
	if !p.resultDir.contains(loc) {
		p.results, p.resultDir = location{}, location{}
	}
	p.loc = loc
	p.entries = nil
	p.visible = p.visible[:0]
	p.marks = map[string]bool{}
	p.visualAnchor = -1
	p.filter = ""
	p.filtering = false
	p.cursor = 0
	p.offset = 0
	p.loadErr = nil
	p.listedAt = time.Time{}
}

// markedSummary describes the selection, e.g. "2 files, 1.5 MiB; 1 directory"
func summary(items []entry) string {
	files, dirs := 0, 0
	var size int64
	for _, e := range items {
		if e.isDir {
			dirs++
		} else {
			files++
			size += max(e.size, 0)
		}
	}
	var parts []string
	if files > 0 {
		parts = append(parts, fmt.Sprintf("%s, %s", plural(files, "file"), sizeText(size)))
	}
	if dirs > 0 {
		parts = append(parts, plural(dirs, "directory"))
	}
	return strings.Join(parts, "; ")
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, word[:len(word)-1])
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// seg is a piece of a row with its own style
type seg struct {
	text string
	st   lipgloss.Style
}

// paintRow renders segs with a shared background so that the row
// colour does not stop at the first styled piece
func paintRow(bg lipgloss.Style, segs ...seg) string {
	var sb strings.Builder
	for _, sg := range segs {
		st := sg.st
		if c := bg.GetBackground(); c != nil {
			if _, none := c.(lipgloss.NoColor); !none {
				st = st.Background(c)
			}
		}
		sb.WriteString(st.Render(sg.text))
	}
	return sb.String()
}

// titleParts splits a location into a remote name and a path for the
// pill shaped pane title
func titleParts(loc location) (string, string) {
	switch {
	case loc.isRemotes():
		return "remotes", ""
	case !strings.HasSuffix(strings.TrimSuffix(loc.root, "/"), ":"):
		return "local", loc.String()
	}
	name := strings.TrimSuffix(strings.TrimSuffix(loc.root, "/"), ":")
	dir := loc.dir
	if strings.HasSuffix(loc.root, "/") {
		dir = "/" + dir
	}
	return name, dir
}

// column widths for a pane of inner width w
func columns(w int) (sizeW, timeW int) {
	sizeW, timeW = 10, 12
	if w < 44 {
		timeW = 0
	}
	if w < 28 {
		sizeW = 0
	}
	return sizeW, timeW
}

// view draws the pane in a box of width by height cells
func (p *pane) view(width, height int, active bool, spin, free string) string {
	border := styleBorder
	if active {
		border = styleBorderFocus
	}
	inner := width - 2
	p.rows = max(height-5, 1)
	p.clampCursor()

	var lines []string
	lines = append(lines, p.header(inner))
	switch {
	case p.loading && len(p.entries) == 0:
		lines = append(lines, " "+spin+styleDim.Render(" "+p.loadingText()))
	case p.loadErr != nil:
		lines = append(lines, styleError.Render(" "+p.loadErr.Error()))
		lines = append(lines, styleDim.Render(" R to retry, ← to go back"))
	default:
		end := min(p.offset+p.rows, p.rowCount())
		for row := p.offset; row < end; row++ {
			lines = append(lines, p.row(row, inner, active))
		}
		if p.rowCount() <= 1 && !p.loading && p.hasParentRow() {
			msg := " (empty)"
			switch {
			case p.filter != "":
				msg = " (nothing matches the filter)"
			case p.loc.search != "":
				msg = " (nothing found)"
			}
			lines = append(lines, styleDim.Render(msg))
		}
	}
	for len(lines) < p.rows+1 {
		lines = append(lines, "")
	}
	lines = append(lines, styleBorder.Render(strings.Repeat("─", inner)))
	lines = append(lines, p.footer(inner, spin, free))

	name, dir := titleParts(p.loc)
	pill := stylePill
	if active {
		pill = stylePillActive
	}
	title := pill.Render(" " + name + " ")
	search := ""
	if p.loc.search != "" {
		search = styleBadge.Render(" find " + p.loc.search + " ")
	}
	if dir != "" {
		room := inner - 6 - ansi.StringWidth(name) - ansi.StringWidth(search)
		title += stylePillPath.Render(" " + strings.TrimRight(fitLeft(dir, room), " ") + " ")
	}
	return pillBox(title+search, lines, width, height, border)
}

// header is the row of column names
func (p *pane) header(w int) string {
	if p.loc.isRemotes() {
		return styleHead.Render(fit("     Name", w-13) + alignRight("Type", 12) + " ")
	}
	sizeW, timeW := columns(w)
	right := ""
	if sizeW > 0 {
		right += alignRight("Size", sizeW)
	}
	if timeW > 0 {
		right += "  " + fit("Modified", timeW-2)
	}
	return styleHead.Render(fit("     Name", w-ansi.StringWidth(right)-1) + right + " ")
}

func (p *pane) footer(w int, spin, free string) string {
	if p.filtering {
		hint := styleDim.Render("text · *.jpg · ~regex · !not ")
		if p.filterErr != nil {
			hint = styleError.Render("bad filter ")
		}
		in := " " + p.filterInput.View()
		gap := w - lipgloss.Width(in) - lipgloss.Width(hint)
		if gap < 1 {
			return fit(in, w)
		}
		return in + strings.Repeat(" ", gap) + hint
	}
	var left string
	switch {
	case p.loading:
		left = spin + styleDim.Render(" "+p.loadingText())
	case len(p.marks) > 0 || p.visualAnchor >= 0:
		items := p.peekSelection()
		left = styleMarked.Render(fmt.Sprintf("● %d marked", len(items))) + styleDim.Render("  "+summary(items))
	default:
		left = styleDim.Render(p.cursorDetails())
	}
	var right []string
	switch {
	case p.filterErr != nil:
		right = append(right, styleError.Render("bad filter: "+p.filter))
	case p.filter != "":
		right = append(right, styleWarn.Render("filter: "+p.filter))
	}
	if !p.listedAt.IsZero() && !p.loading {
		if age := time.Since(p.listedAt); age > time.Minute {
			right = append(right, "listed "+ago(age))
		}
	}
	switch {
	case p.loc.search != "":
		if !p.loading {
			right = append(right, fmt.Sprintf("%d found", len(p.entries)))
		}
	case free != "":
		right = append(right, free+" free")
	case p.loc.isRemotes():
		right = append(right, plural(len(p.entries), "location"))
	default:
		right = append(right, plural(len(p.entries), "item"))
	}
	r := styleDim.Render(strings.Join(right, " · ") + " ")
	gap := w - 1 - ansi.StringWidth(left) - ansi.StringWidth(r)
	if gap < 1 {
		return fit(" "+left, w)
	}
	return " " + left + strings.Repeat(" ", gap) + r
}

// loadingText says what the pane is waiting for
func (p *pane) loadingText() string {
	if p.loc.search == "" {
		return "listing…"
	}
	return fmt.Sprintf("searching… %d found in %d items", len(p.entries), p.scanned)
}

// cursorDetails describes the item under the cursor in one line
func (p *pane) cursorDetails() string {
	e := p.current()
	switch {
	case e == nil && p.loc.search != "":
		return ".. leaves the search"
	case e == nil && p.loc == p.resultDir:
		return ".. goes back to the search results"
	case e == nil && p.hasParentRow():
		return ".. goes up to " + p.loc.parent().String()
	case e == nil:
		return "n sets up a new remote"
	case e.remoteType != "":
		if e.desc != "" {
			return e.name + " · " + e.remoteType + " · " + e.desc
		}
		return e.name + " · " + e.remoteType
	case e.isDir:
		return e.name + "/"
	}
	s := e.name + " · " + sizeText(e.size)
	if !e.modTime.IsZero() {
		s += " · " + e.modTime.Local().Format("2006-01-02 15:04")
	}
	return s
}

// peekSelection returns the marked entries including the visual range
// without changing any state
func (p *pane) peekSelection() []entry {
	var out []entry
	for row := 0; row < p.rowCount(); row++ {
		e := p.entryAt(row)
		if e != nil && (p.marks[e.name] || p.inVisual(row)) {
			out = append(out, *e)
		}
	}
	return out
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}

// fileIcon returns a symbol and a colour for an entry
func fileIcon(e *entry) (string, color.Color) {
	c := lipgloss.Color
	switch {
	case e.remoteType == "local":
		return "⌂", c(pal.teal)
	case e.remoteType != "":
		return "◆", c(pal.mauve)
	case e.isDir:
		return "▸", c(pal.blue)
	}
	switch strings.ToLower(path.Ext(e.name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".heic", ".heif", ".webp", ".tif", ".tiff", ".bmp", ".svg", ".raw", ".arw", ".cr2", ".nef", ".dng":
		return "▣", c(pal.peach)
	case ".mp4", ".mov", ".mkv", ".avi", ".webm", ".m4v", ".wmv":
		return "▶", c(pal.pink)
	case ".mp3", ".flac", ".wav", ".m4a", ".ogg", ".opus", ".aac":
		return "♪", c(pal.teal)
	case ".zip", ".tar", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar", ".zst":
		return "▤", c(pal.yellow)
	}
	return "≡", c(pal.lavender)
}

// row draws one row of the listing
func (p *pane) row(row, width int, active bool) string {
	e := p.entryAt(row)
	bg := lipgloss.NewStyle()
	isCursor := row == p.cursor
	if isCursor {
		bg = styleCursorDim
		if active {
			bg = styleCursor
		}
	}
	bar := " "
	if isCursor && active {
		bar = "▌"
	}
	if e == nil {
		return paintRow(bg, seg{bar, styleBorderFocus}, seg{fit("    ..", width-1), styleDir})
	}
	marked := p.marks[e.name] || p.inVisual(row)
	mark := " "
	if marked {
		mark = "●"
	}
	icon, iconColor := fileIcon(e)
	nameSt := lipgloss.NewStyle()
	if e.isDir {
		nameSt = styleDir
	}
	if marked {
		nameSt = styleMarked
	}

	var right string
	if p.loc.isRemotes() {
		right = alignRight(e.remoteType, 12) + " "
	} else {
		sizeW, timeW := columns(width)
		if sizeW > 0 {
			s := ""
			if !e.isDir {
				s = sizeText(e.size)
			}
			right += alignRight(s, sizeW)
		}
		if timeW > 0 {
			t := ""
			switch {
			case e.lazyTime:
				t = "…"
			case !e.modTime.IsZero():
				t = e.modTime.Local().Format("2006-01-02")
			}
			right += "  " + fit(t, timeW-2)
		}
		right += " "
	}
	nameW := width - 5 - ansi.StringWidth(right)
	return paintRow(bg,
		seg{bar, styleBorderFocus},
		seg{mark + " ", styleMarked},
		seg{icon + " ", lipgloss.NewStyle().Foreground(iconColor)},
		seg{fit(e.name, nameW), nameSt},
		seg{right, styleDim},
	)
}
