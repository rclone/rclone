package log

import (
	"context"
	"log/slog"
	"sync"

	"github.com/rclone/rclone/fs/rc"
)

// logRingSize is the number of recent log lines kept for core/log.
const logRingSize = 2000

type logLine struct {
	Seq   int64  `json:"seq"`
	Level string `json:"level"`
	Text  string `json:"text"`
}

var logRing struct {
	mu      sync.Mutex
	started bool
	lines   []logLine // circular buffer
	next    int64     // seq of the next line to be written
}

func startLogRing() {
	logRing.mu.Lock()
	defer logRing.mu.Unlock()
	if logRing.started {
		return
	}
	logRing.started = true
	logRing.lines = make([]logLine, logRingSize)
	logRing.next = 1
	Handler.AddOutput(false, func(level slog.Level, text string) {
		logRing.mu.Lock()
		defer logRing.mu.Unlock()
		logRing.lines[logRing.next%logRingSize] = logLine{Seq: logRing.next, Level: slogLevelToString(level), Text: text}
		logRing.next++
	})
}

func init() {
	rc.Add(rc.Call{
		Path:  "core/log",
		Fn:    rcLog,
		Title: "Returns recent log lines.",
		Help: `This returns log lines from an in-memory buffer of the most recent
2000 lines, so a client can show the log while jobs run.

The buffer starts on the first call to core/log, so lines logged before
that are not available. Lines are logged at the current log level, and
are not split by job.

Parameters:

- since - only return lines with a seq greater than this (default 0)

Returns:

- lines - list of {seq, level, text}
- next - pass this as "since" in the next call
- dropped - true if lines after "since" have already been discarded
`,
	})
}

func rcLog(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	since, err := in.GetInt64("since")
	if rc.NotErrParamNotFound(err) {
		return nil, err
	}
	startLogRing()
	logRing.mu.Lock()
	defer logRing.mu.Unlock()
	first := max(int64(1), logRing.next-logRingSize)
	dropped := since < first-1
	fromSeq := max(since, first-1)
	fromSeq = min(fromSeq, logRing.next-1)
	from := fromSeq + 1
	lines := make([]logLine, 0, logRing.next-from)
	for seq := from; seq < logRing.next; seq++ {
		lines = append(lines, logRing.lines[seq%logRingSize])
	}
	return rc.Params{
		"lines":   lines,
		"next":    logRing.next - 1,
		"dropped": dropped,
	}, nil
}
