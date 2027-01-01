package log

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setConsole points consoleOutput at a buffer for the duration of the test
func setConsole(t *testing.T) *bytes.Buffer {
	buf := &bytes.Buffer{}
	oldConsole := consoleOutput
	consoleOutput = buf
	t.Cleanup(func() { consoleOutput = oldConsole })
	return buf
}

// saveLogging restores the logging globals that tests change
func saveLogging(t *testing.T) {
	oldOpt := Opt
	oldLoggingToFile := loggingToFile
	Handler.mu.Lock()
	oldWriter, oldFormat, oldExtra := Handler.writer, Handler.format, Handler.outputExtra
	Handler.mu.Unlock()
	oldLevel := Handler.levelVar.Level()
	t.Cleanup(func() {
		if c, ok := Handler.writer.(io.Closer); ok && Handler.writer != oldWriter {
			_ = c.Close()
		}
		Opt = oldOpt
		loggingToFile = oldLoggingToFile
		Handler.mu.Lock()
		Handler.writer, Handler.format, Handler.outputExtra = oldWriter, oldFormat, oldExtra
		Handler.mu.Unlock()
		Handler.SetLevel(oldLevel)
	})
}

func TestPrintToConsole(t *testing.T) {
	console := setConsole(t)
	saveLogging(t)
	Handler.setFormat(0)
	Handler.SetLevel(fs.SlogLevelNotice)

	loggingToFile = false
	PrintToConsole("not logging to a file")
	assert.Equal(t, "", console.String())

	loggingToFile = true
	PrintToConsole("Failed to copy: boom")
	assert.Equal(t, "NOTICE: Failed to copy: boom\n", console.String())

	console.Reset()
	Handler.setFormat(logFormatJSON)
	PrintToConsole("Failed to copy: boom")
	assert.Equal(t, "NOTICE: Failed to copy: boom\n", console.String(), "console gets text with --use-json-log")

	console.Reset()
	Handler.SetLevel(slog.LevelError)
	PrintToConsole("hidden by -q")
	assert.Equal(t, "", console.String())
}

func TestConsoleCritical(t *testing.T) {
	console := setConsole(t)
	logFile := &bytes.Buffer{}
	h := NewOutputHandler(logFile, nil, logFormatDate|logFormatTime)
	h.AddOutput(false, consoleCritical)

	for _, level := range []slog.Level{slog.LevelInfo, fs.SlogLevelNotice, slog.LevelError, fs.SlogLevelCritical} {
		r := slog.NewRecord(t0, level, slogLevelToString(level), 0)
		require.NoError(t, h.Handle(context.Background(), r))
	}

	assert.Equal(t, "2020/01/02 03:04:05 CRITICAL: CRITICAL\n", console.String())
	assert.Contains(t, logFile.String(), "ERROR : ERROR\n")
	assert.Contains(t, logFile.String(), "CRITICAL: CRITICAL\n")
}

func TestInitLoggingConsole(t *testing.T) {
	console := setConsole(t)
	logFile := filepath.Join(t.TempDir(), "rclone.log")
	saveLogging(t)
	loggingToFile = false

	// Without a log file critical messages only go to the log
	Opt.File = ""
	Handler.setWriter(io.Discard)
	InitLogging()
	fs.LogPrintf(fs.LogLevelCritical, nil, "not copied to the console")
	assert.False(t, loggingToFile)
	assert.Equal(t, "", console.String())

	Opt.File = logFile
	Opt.MaxSize = fs.Mebi // use log rotation so the test's stderr isn't redirected

	// A second call mustn't print critical messages twice
	InitLogging()
	InitLogging()
	Handler.setFormat(0)

	fs.Logf(nil, "only in the log file")
	fs.LogPrintf(fs.LogLevelCritical, nil, "on the console")

	assert.Equal(t, "CRITICAL: on the console\n", console.String())
}
