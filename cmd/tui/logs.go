//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/operations"
)

const maxLogLines = 5000

type logLine struct {
	level slog.Level
	text  string
	group string // stats group of the job that logged it, if known
}

// pendingLog is a message being logged by a job
type pendingLog struct {
	message, group string
}

// logBuffer keeps the newest log lines in memory
type logBuffer struct {
	mu      sync.Mutex
	lines   []logLine
	version uint64
	errors  int
	pending []pendingLog
}

func (b *logBuffer) add(level slog.Level, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// The formatted text contains the message of the record that
	// jobLogHandler is passing on, which says which job logged it
	group := ""
	for i, p := range b.pending {
		if strings.Contains(text, p.message) {
			group = p.group
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			break
		}
	}
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		b.lines = append(b.lines, logLine{level: level, text: line, group: group})
	}
	if over := len(b.lines) - maxLogLines; over > 0 {
		b.lines = append(b.lines[:0], b.lines[over:]...)
	}
	if level >= slog.LevelError {
		b.errors++
	}
	b.version++
}

func (b *logBuffer) snapshot() ([]logLine, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]logLine(nil), b.lines...), b.version
}

// forGroup returns the last n lines logged by the jobs of a stats group
func (b *logBuffer) forGroup(group string, n int) []logLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []logLine
	for i := len(b.lines) - 1; i >= 0 && len(out) < n; i-- {
		if b.lines[i].group == group {
			out = append(out, b.lines[i])
		}
	}
	slices.Reverse(out)
	return out
}

// jobLogHandler notes the stats group of each record, so that log
// lines can be shown with the job that wrote them. The records that
// carry a context with a stats group come from jobs.
type jobLogHandler struct {
	next slog.Handler
	b    *logBuffer
}

func (h *jobLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *jobLogHandler) Handle(ctx context.Context, r slog.Record) error {
	group, ok := accounting.StatsGroupFromContext(ctx)
	if !ok || r.Message == "" {
		return h.next.Handle(ctx, r)
	}
	p := pendingLog{message: strings.TrimSpace(r.Message), group: group}
	h.b.mu.Lock()
	h.b.pending = append(h.b.pending, p)
	h.b.mu.Unlock()
	err := h.next.Handle(ctx, r)
	// Forget the message if the output did not reach the buffer
	h.b.mu.Lock()
	for i := range h.b.pending {
		if h.b.pending[i] == p {
			h.b.pending = append(h.b.pending[:i], h.b.pending[i+1:]...)
			break
		}
	}
	h.b.mu.Unlock()
	return err
}

func (h *jobLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &jobLogHandler{next: h.next.WithAttrs(attrs), b: h.b}
}

func (h *jobLogHandler) WithGroup(name string) slog.Handler {
	return &jobLogHandler{next: h.next.WithGroup(name), b: h.b}
}

func (b *logBuffer) errorCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errors
}

// capture sends the rclone log into the buffer so it does not draw
// over the screen. stop restores the log and prints the errors.
func (b *logBuffer) capture() (stop func()) {
	redirected := log.Redirected()
	if redirected {
		// The log already goes to a file, so keep a copy
		log.Handler.AddOutput(false, b.add)
	} else {
		log.Handler.SetOutput(b.add)
	}
	oldPrintf := operations.SyncPrintf
	operations.SyncPrintf = func(format string, a ...any) {
		b.add(fs.SlogLevelNotice, fmt.Sprintf(format, a...))
	}
	fs.SetLogger(&jobLogHandler{next: log.Handler, b: b})
	return func() {
		fs.SetLogger(log.Handler)
		operations.SyncPrintf = oldPrintf
		if redirected {
			return
		}
		log.Handler.ResetOutput()
		lines, _ := b.snapshot()
		for _, l := range lines {
			if l.level >= slog.LevelError {
				_, _ = fmt.Fprintln(os.Stderr, strings.TrimSpace(l.text))
			}
		}
	}
}

// logDialog shows the log and follows new lines
type logDialog struct {
	*textDialog
	version uint64
	follow  bool
	onlyErr bool
}

var hintErrorsOnly = key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "errors only"))

func newLogDialog(a *app) *logDialog {
	d := &logDialog{textDialog: newTextDialog("Log", nil), follow: true}
	d.wide = true
	d.refresh(a, true)
	d.onKey = func(k tea.KeyPressMsg) (tea.Cmd, bool) {
		switch k.String() {
		case "e":
			d.onlyErr = !d.onlyErr
			d.refresh(a, true)
			return nil, true
		case "G", "end":
			d.follow = true
		default:
			d.follow = false
		}
		return nil, false
	}
	return d
}

func (d *logDialog) refresh(a *app, force bool) {
	lines, version := a.logs.snapshot()
	if version == d.version && !force {
		return
	}
	d.version = version
	d.lines = d.lines[:0]
	for _, l := range lines {
		if d.onlyErr && l.level < slog.LevelError {
			continue
		}
		text := l.text
		if l.group != "" {
			text = "#" + strings.TrimPrefix(l.group, "job/") + " " + text
		}
		switch {
		case l.level >= slog.LevelError:
			text = styleError.Render(text)
		case l.level >= slog.LevelWarn || l.level == fs.SlogLevelNotice:
			text = styleWarn.Render(text)
		case l.level < slog.LevelInfo:
			text = styleDim.Render(text)
		}
		d.lines = append(d.lines, text)
	}
	if len(d.lines) == 0 {
		d.lines = append(d.lines, styleDim.Render("Nothing logged yet. Use -v or -vv for more detail."))
	}
	d.title = "Log"
	if d.onlyErr {
		d.title = "Log (errors only)"
	}
}

func (d *logDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	switch msg.(type) {
	case tickMsg:
		d.refresh(a, false)
	case tea.MouseWheelMsg:
		cmd, done := d.textDialog.update(a, msg)
		d.follow = d.vp.AtBottom()
		return cmd, done
	}
	return d.textDialog.update(a, msg)
}

func (d *logDialog) view(a *app) string {
	s := d.textDialog.view(a)
	if d.follow {
		d.vp.GotoBottom()
		s = d.textDialog.view(a)
	}
	return s
}

func (d *logDialog) hints() []key.Binding {
	return []key.Binding{hintScroll, hintErrorsOnly, hintClose}
}
