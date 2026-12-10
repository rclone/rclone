package flags

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

// captureLog returns a buffer receiving the debug log for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	fs.SetLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() { fs.SetLogger(slog.Default().Handler()) })
	ci := fs.GetConfig(context.Background())
	oldLevel := ci.LogLevel
	t.Cleanup(func() { ci.LogLevel = oldLevel })
	ci.LogLevel = fs.LogLevelDebug
	return &buf
}

// TestInstallFlagRedactsEnvironment checks that values set from
// environment variables are only shown in the log when they are known
// not to be secret.
func TestInstallFlagRedactsEnvironment(t *testing.T) {
	t.Run("PlainFlag", func(t *testing.T) {
		t.Setenv("RCLONE_TEST_HEADER", "Authorization,Bearer potato")
		buf := captureLog(t)
		var headers []string
		StringArrayVarP(pflag.NewFlagSet("test", pflag.ContinueOnError), &headers, "test-header", "", nil, "", "")
		assert.Equal(t, []string{"Authorization,Bearer potato"}, headers)
		assert.Contains(t, buf.String(), "RCLONE_TEST_HEADER")
		assert.NotContains(t, buf.String(), "potato")
	})

	t.Run("PlainNonStringFlag", func(t *testing.T) {
		t.Setenv("RCLONE_TEST_STATS", "173ms")
		buf := captureLog(t)
		var stats time.Duration
		DurationVarP(pflag.NewFlagSet("test", pflag.ContinueOnError), &stats, "test-stats", "", 0, "", "")
		assert.Equal(t, 173*time.Millisecond, stats)
		assert.Contains(t, buf.String(), "173ms")
	})

	options := fs.Options{{
		Name:    "test_plain",
		Default: "",
	}, {
		Name:      "test_secret",
		Default:   "",
		Sensitive: true,
	}}

	t.Run("Option", func(t *testing.T) {
		t.Setenv("RCLONE_TEST_PLAIN", "sausage")
		buf := captureLog(t)
		AddFlagsFromOptions(pflag.NewFlagSet("test", pflag.ContinueOnError), "", options)
		assert.Contains(t, buf.String(), "sausage")
	})

	t.Run("SensitiveOption", func(t *testing.T) {
		t.Setenv("RCLONE_TEST_SECRET", "potato")
		buf := captureLog(t)
		AddFlagsFromOptions(pflag.NewFlagSet("test", pflag.ContinueOnError), "", options)
		assert.Contains(t, buf.String(), "RCLONE_TEST_SECRET")
		assert.NotContains(t, buf.String(), "potato")
	})
}
