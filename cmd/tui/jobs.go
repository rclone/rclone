//go:build !plan9 && !js && !aix

package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/progress"
	tea "charm.land/bubbletea/v2"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fs/rc/jobs"
)

// jobSpec describes work to run in the background
type jobSpec struct {
	title   string
	cmds    []string   // the equivalent rclone command lines
	touches []location // directories to list again when the job ends
	run     func(ctx context.Context) error
	// done runs on the UI goroutine when the job ends
	done func(j *job) tea.Cmd
	// quiet jobs only report errors in the status line
	quiet bool
}

// job is a running or finished background task
type job struct {
	spec      jobSpec
	rc        *jobs.Job
	group     string
	start     time.Time
	end       time.Time
	finished  bool
	cancelled bool
	err       error
	stats     jobStats
}

// jobDoneMsg is sent when a job ends
type jobDoneMsg struct {
	j *job
}

// transferStat is one file being transferred
type transferStat struct {
	name    string
	bytes   int64
	size    int64
	percent int64
	speed   float64
}

// jobStats is a snapshot of the stats group of a job
type jobStats struct {
	bytes, totalBytes        int64
	speed                    float64
	eta                      time.Duration
	hasETA                   bool
	transfers, totalTransfer int64
	checks, totalChecks      int64
	deletes, renames         int64
	errors                   int64
	lastError                string
	transferring             []transferStat
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	}
	return 0
}

func readStats(ctx context.Context, group string) jobStats {
	out, err := accounting.StatsGroup(ctx, group).RemoteStats(false)
	if err != nil {
		return jobStats{}
	}
	s := jobStats{
		bytes:         toInt64(out["bytes"]),
		totalBytes:    toInt64(out["totalBytes"]),
		speed:         toFloat(out["speed"]),
		transfers:     toInt64(out["transfers"]),
		totalTransfer: toInt64(out["totalTransfers"]),
		checks:        toInt64(out["checks"]),
		totalChecks:   toInt64(out["totalChecks"]),
		deletes:       toInt64(out["deletes"]),
		renames:       toInt64(out["renames"]),
		errors:        toInt64(out["errors"]),
	}
	if eta, ok := out["eta"].(float64); ok {
		s.eta = time.Duration(eta) * time.Second
		s.hasETA = true
	}
	if e, ok := out["lastError"].(string); ok {
		s.lastError = e
	}
	if trs, ok := out["transferring"].([]rc.Params); ok {
		for _, tr := range trs {
			name, _ := tr["name"].(string)
			s.transferring = append(s.transferring, transferStat{
				name:    name,
				bytes:   toInt64(tr["bytes"]),
				size:    toInt64(tr["size"]),
				percent: toInt64(tr["percentage"]),
				speed:   toFloat(tr["speedAvg"]),
			})
		}
	}
	return s
}

// fraction returns how far the job is, or -1 if unknown
func (s *jobStats) fraction() float64 {
	switch {
	case s.totalBytes > 0:
		return min(float64(s.bytes)/float64(s.totalBytes), 1)
	case s.totalTransfer > 0:
		return min(float64(s.transfers)/float64(s.totalTransfer), 1)
	case s.totalChecks > 0:
		return min(float64(s.checks)/float64(s.totalChecks), 1)
	}
	return -1
}

// text describes the stats in one line
func (s *jobStats) text() string {
	var parts []string
	if s.totalBytes > 0 {
		parts = append(parts, fmt.Sprintf("%s / %s", sizeText(s.bytes), sizeText(s.totalBytes)))
	}
	if s.speed > 0 {
		parts = append(parts, sizeText(int64(s.speed))+"/s")
	}
	if s.hasETA && s.eta > 0 {
		parts = append(parts, "ETA "+duration(s.eta))
	}
	if s.totalTransfer > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d files", s.transfers, s.totalTransfer))
	}
	if s.checks > 0 && s.totalTransfer == 0 {
		parts = append(parts, fmt.Sprintf("%d checked", s.checks))
	}
	if s.deletes > 0 {
		parts = append(parts, fmt.Sprintf("%d deleted", s.deletes))
	}
	if s.renames > 0 {
		parts = append(parts, fmt.Sprintf("%d renamed", s.renames))
	}
	if s.errors > 0 {
		parts = append(parts, styleError.Render(plural(int(s.errors), "error")))
	}
	return strings.Join(parts, " · ")
}

func duration(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func (j *job) elapsed() time.Duration {
	if j.finished {
		return j.end.Sub(j.start)
	}
	return time.Since(j.start)
}

// state returns an icon and a word for the job state
func (j *job) state() (string, string) {
	switch {
	case !j.finished:
		return "▶", "running"
	case j.cancelled:
		return styleWarn.Render("■"), "cancelled"
	case j.err != nil:
		return styleError.Render("✗"), "failed"
	}
	return styleOK.Render("✓"), "done"
}

// startJob runs spec in the background as an rc job
func (a *app) startJob(spec jobSpec) tea.Cmd {
	_, cmd := a.runJob(spec)
	return cmd
}

// runJob is startJob that also returns the job, or nil on error
func (a *app) runJob(spec jobSpec) (*job, tea.Cmd) {
	j := &job{spec: spec, start: time.Now()}
	rcJob, _, err := jobs.NewJob(a.ctx, func(ctx context.Context, in rc.Params) (rc.Params, error) {
		return nil, spec.run(ctx)
	}, rc.Params{"_async": true})
	if err != nil {
		a.setError(err)
		return nil, nil
	}
	j.rc = rcJob
	j.group = rcJob.Group
	a.jobs = append(a.jobs, j)
	send := a.send
	rcJob.OnFinish(func() { send(jobDoneMsg{j: j}) })
	return j, a.startTicking()
}

// onJobDone handles the end of a job
func (a *app) onJobDone(j *job) tea.Cmd {
	j.finished = true
	j.end = time.Now()
	j.stats = readStats(a.ctx, j.group)
	// The fields are written before the listeners run
	if !j.rc.Success {
		j.err = errors.New(j.rc.Error)
		if j.cancelled {
			j.err = context.Canceled
		}
	}
	var cmds []tea.Cmd
	for _, loc := range j.spec.touches {
		cmds = append(cmds, a.invalidate(loc))
	}
	switch {
	case j.cancelled:
		a.setStatus(styleWarn.Render("Cancelled: ") + j.spec.title)
	case j.err != nil:
		a.setError(fmt.Errorf("%s: %w", j.spec.title, j.err))
	case !j.spec.quiet:
		a.setStatus(styleOK.Render("Done: ") + j.spec.title + " (" + duration(j.elapsed()) + ")")
	}
	if j.spec.done != nil {
		cmds = append(cmds, j.spec.done(j))
	}
	return tea.Batch(cmds...)
}

// cancelJob stops a running job
func (a *app) cancelJob(j *job) {
	if j.finished {
		return
	}
	j.cancelled = true
	go j.rc.Stop()
}

// dismissJob removes a finished job and its stats
func (a *app) dismissJob(j *job) {
	if !j.finished {
		return
	}
	for i := range a.jobs {
		if a.jobs[i] == j {
			a.jobs = append(a.jobs[:i], a.jobs[i+1:]...)
			break
		}
	}
	_, _ = callRc(a.ctx, "core/stats-delete", rc.Params{"group": j.group})
}

func (a *app) runningJobs() (n int) {
	for _, j := range a.jobs {
		if !j.finished {
			n++
		}
	}
	return n
}

// pollJobs refreshes the stats of the running jobs
func (a *app) pollJobs() {
	for _, j := range a.jobs {
		if !j.finished {
			j.stats = readStats(a.ctx, j.group)
		}
	}
}

func newProgressBar(width int) progress.Model {
	return progress.New(
		progress.WithWidth(width),
		progress.WithoutPercentage(),
		progress.WithColors(colorAccent, colorTeal),
		progress.WithFillCharacters('━', '─'),
	)
}

// jobLine draws the newest running job in one line
func (a *app) jobLine(width int) string {
	var j *job
	for i := len(a.jobs) - 1; i >= 0; i-- {
		if !a.jobs[i].finished {
			j = a.jobs[i]
			break
		}
	}
	if j == nil {
		return ""
	}
	more := ""
	if n := a.runningJobs() - 1; n > 0 {
		more = styleDim.Render(fmt.Sprintf(" +%d more (w)", n))
	}
	bar := ""
	if f := j.stats.fraction(); f >= 0 {
		bar = newProgressBar(16).ViewAs(f) + fmt.Sprintf(" %3d%% ", int(f*100))
	} else {
		bar = a.spinner.View() + " "
	}
	title := fit(j.spec.title, min(40, width/3))
	return fit(" "+strings.TrimRight(title, " ")+"  "+bar+j.stats.text()+more, width)
}

// jobsDialog lists the jobs
type jobsDialog struct {
	cursor int
	zs     []zone
}

func (d *jobsDialog) zones() []zone { return d.zs }

var (
	hintCancelJob  = key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "cancel job"))
	hintJobDetail  = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "details"))
	hintClearJobs  = key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "clear finished"))
	hintDismissJob = key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "remove"))
)

// ordered returns the jobs newest first
func (a *app) orderedJobs() []*job {
	out := make([]*job, 0, len(a.jobs))
	for i := len(a.jobs) - 1; i >= 0; i-- {
		out = append(out, a.jobs[i])
	}
	return out
}

func (d *jobsDialog) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	list := a.orderedJobs()
	if w, ok := msg.(tea.MouseWheelMsg); ok {
		d.cursor = max(min(d.cursor+wheelDelta(w), len(list)-1), 0)
		return nil, false
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	var cur *job
	if d.cursor >= 0 && d.cursor < len(list) {
		cur = list[d.cursor]
	}
	switch k.String() {
	case "esc", "q", "w":
		return nil, true
	case "up", "k":
		d.cursor = max(d.cursor-1, 0)
	case "down", "j":
		d.cursor = min(d.cursor+1, len(list)-1)
	case "x":
		if cur != nil && !cur.finished {
			a.pushOverlay(&confirmDialog{
				title:   "Cancel job",
				lines:   []string{"Cancel " + cur.spec.title + "?", "Files that are already transferred stay where they are."},
				yesText: "Cancel job",
				danger:  true,
				onYes: func() tea.Cmd {
					a.cancelJob(cur)
					return nil
				},
			})
		}
	case "d":
		if cur != nil {
			a.dismissJob(cur)
		}
	case "c":
		for _, j := range list {
			a.dismissJob(j)
		}
		d.cursor = 0
	case "enter":
		if cur != nil {
			a.pushOverlay(newJobDetail(a.logs, cur))
		}
	}
	return nil, false
}

func (d *jobsDialog) view(a *app) string {
	width := dialogWidth(a, a.width)
	inner := width - 4
	list := a.orderedJobs()
	var body []string
	if len(list) == 0 {
		body = append(body, styleDim.Render("No jobs yet. Copy, move, delete and sync run here."))
	}
	d.cursor = min(d.cursor, len(list)-1)
	rows := max((a.height-8)/2, 1)
	offset := max(d.cursor-rows+1, 0)
	d.zs = d.zs[:0]
	for i := offset; i < len(list) && i < offset+rows; i++ {
		j := list[i]
		row := i
		for line := 0; line < 2; line++ {
			d.zs = append(d.zs, zone{x: dialogX, y: dialogY + len(body) + line, w: inner, act: func() (tea.Cmd, bool) {
				d.cursor = row
				return nil, false
			}})
		}
		icon, state := j.state()
		first := fmt.Sprintf("%s %s", icon, j.spec.title)
		right := fmt.Sprintf("%s %s", state, duration(j.elapsed()))
		line1 := fit(first, inner-len(right)-1) + " " + styleDim.Render(right)
		var line2 string
		if !j.finished {
			if f := j.stats.fraction(); f >= 0 {
				line2 = "  " + newProgressBar(24).ViewAs(f) + fmt.Sprintf(" %3d%%  ", int(f*100))
			} else {
				line2 = "  " + a.spinner.View() + " "
			}
			line2 += j.stats.text()
		} else if j.err != nil && !j.cancelled {
			line2 = "  " + styleError.Render(j.err.Error())
		} else {
			line2 = "  " + styleDim.Render(j.stats.text())
		}
		if i == d.cursor {
			line1 = styleCursor.Render(fit(first, inner-len(right)-1) + " " + right)
		}
		body = append(body, line1, fit(line2, inner))
	}
	title := fmt.Sprintf("Jobs (%d running)", a.runningJobs())
	return dialogBox(title, body, width, styleBorderFocus)
}

func (d *jobsDialog) hints() []key.Binding {
	return []key.Binding{hintChoose, hintJobDetail, hintCancelJob, hintDismissJob, hintClearJobs, hintClose}
}

// jobDetail shows one job in full
type jobDetail struct {
	*textDialog
	j    *job
	logs *logBuffer
}

func newJobDetail(logs *logBuffer, j *job) *jobDetail {
	d := &jobDetail{textDialog: newTextDialog(j.spec.title, nil), j: j, logs: logs}
	d.refresh()
	return d
}

func (d *jobDetail) refresh() {
	j := d.j
	_, state := j.state()
	lines := []string{
		fmt.Sprintf("State:    %s after %s", state, duration(j.elapsed())),
		"Started:  " + j.start.Format("15:04:05"),
	}
	if t := j.stats.text(); t != "" {
		lines = append(lines, "Progress: "+t)
	}
	if j.err != nil && !j.cancelled {
		lines = append(lines, "", styleError.Render("Error: "+j.err.Error()))
	}
	if j.stats.lastError != "" {
		lines = append(lines, "", styleError.Render("Last error: "+j.stats.lastError))
	}
	if len(j.stats.transferring) > 0 {
		lines = append(lines, "", styleTitle.Render("Transferring"))
		for _, tr := range j.stats.transferring {
			lines = append(lines, fmt.Sprintf("  %3d%% %10s/s  %s", tr.percent, sizeText(int64(tr.speed)), tr.name))
		}
	}
	if len(j.spec.cmds) > 0 {
		lines = append(lines, "", styleTitle.Render("Equivalent commands"))
		for _, c := range j.spec.cmds {
			lines = append(lines, "  "+c)
		}
	}
	if logged := d.logs.forGroup(j.group, 20); len(logged) > 0 {
		lines = append(lines, "", styleTitle.Render("Log"))
		for _, l := range logged {
			text := "  " + l.text
			if l.level >= slog.LevelError {
				text = styleError.Render(text)
			}
			lines = append(lines, text)
		}
	}
	if j.rc != nil {
		lines = append(lines, "", styleDim.Render(fmt.Sprintf("rc job %d, stats group %q", j.rc.ID, j.group)))
	}
	d.lines = lines
}

func (d *jobDetail) update(a *app, msg tea.Msg) (tea.Cmd, bool) {
	if _, ok := msg.(tickMsg); ok {
		d.refresh()
	}
	return d.textDialog.update(a, msg)
}
