package fs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetConfig(t *testing.T) {
	ctx := context.Background()

	// Check nil
	//lint:ignore SA1012 false positive when running staticcheck, we want to test passing a nil Context and therefore ignore lint suggestion to use context.TODO
	//nolint:staticcheck // Don't include staticcheck when running golangci-lint to avoid SA1012
	config := GetConfig(nil)
	assert.Equal(t, globalConfig, config)

	// Check empty config
	config = GetConfig(ctx)
	assert.Equal(t, globalConfig, config)

	// Check adding a config
	ctx2, config2 := AddConfig(ctx)
	config2.Transfers++
	assert.NotEqual(t, config2, config)

	// Check can get config back
	config2ctx := GetConfig(ctx2)
	assert.Equal(t, config2, config2ctx)
}

// The rc request marker must survive CopyConfig, which is how rclone
// does detach context but keep config.
func TestRCRequestContext(t *testing.T) {
	ctx := context.Background()
	assert.False(t, IsRCRequest(ctx))

	rcCtx := WithRCRequest(ctx)
	assert.True(t, IsRCRequest(rcCtx))

	// CopyConfig carries the marker even when there is no config to copy
	assert.True(t, IsRCRequest(CopyConfig(context.Background(), rcCtx)))
	// and when there is
	rcCtx, _ = AddConfig(rcCtx)
	assert.True(t, IsRCRequest(CopyConfig(context.Background(), rcCtx)))
	// An unmarked context stays unmarked
	assert.False(t, IsRCRequest(CopyConfig(context.Background(), ctx)))
}

// setReloadHooks replaces the reload hooks for the duration of the test
func setReloadHooks(t *testing.T, hooks ...func(*ConfigInfo) error) {
	reloadHooksMu.Lock()
	old := reloadHooks
	reloadHooks = nil
	reloadHooksMu.Unlock()
	t.Cleanup(func() {
		reloadHooksMu.Lock()
		reloadHooks = old
		reloadHooksMu.Unlock()
	})
	for _, hook := range hooks {
		AddReloadHook(hook)
	}
}

// Check must normalise the config without running the reload hooks,
// so it is safe to use on a config for a single call.
func TestConfigInfoCheck(t *testing.T) {
	reloaded := false
	setReloadHooks(t, func(*ConfigInfo) error {
		reloaded = true
		return nil
	})

	_, ci := AddConfig(context.Background())
	ci.Transfers = 0
	ci.Checkers = -1
	ci.LowLevelRetries = 0
	ci.Retries = -5
	require.NoError(t, ci.Check())
	assert.Equal(t, 1, ci.Transfers)
	assert.Equal(t, 1, ci.Checkers)
	assert.Equal(t, 1, ci.LowLevelRetries)
	assert.Equal(t, 1, ci.Retries)
	assert.False(t, reloaded)

	ci.CompareDest = []string{"a:"}
	ci.CopyDest = []string{"b:"}
	assert.ErrorContains(t, ci.Check(), "compare-dest")

	_, ci = AddConfig(context.Background())
	require.NoError(t, ci.Reload(context.Background()))
	assert.True(t, reloaded)
}

func TestConfigInfoCheckDumpLogLevel(t *testing.T) {
	for _, test := range []struct {
		dump DumpFlags
		want LogLevel
	}{
		{0, LogLevelInfo},
		{DumpFilters, LogLevelInfo},
		{DumpHeaders, LogLevelDebug},
		{DumpFilters | DumpHeaders, LogLevelDebug},
	} {
		_, ci := AddConfig(context.Background())
		ci.LogLevel = LogLevelInfo
		ci.Dump = test.dump
		require.NoError(t, ci.Check())
		assert.Equal(t, test.want, ci.LogLevel, "dump=%s", test.dump)
	}
}

// Reload must run the hooks in order with the config, stopping at the
// first error.
func TestConfigInfoReloadHooks(t *testing.T) {
	var calls []string
	hook := func(name string, err error) func(*ConfigInfo) error {
		return func(ci *ConfigInfo) error {
			calls = append(calls, fmt.Sprintf("%s:%d", name, ci.Transfers))
			return err
		}
	}
	setReloadHooks(t, hook("a", nil), hook("b", errors.New("boom")), hook("c", nil))

	_, ci := AddConfig(context.Background())
	ci.Transfers = 7
	assert.ErrorContains(t, ci.Reload(context.Background()), "boom")
	assert.Equal(t, []string{"a:7", "b:7"}, calls)

	// A config which fails Check runs no hooks
	calls = nil
	ci.CompareDest = []string{"a:"}
	ci.CopyDest = []string{"b:"}
	assert.Error(t, ci.Reload(context.Background()))
	assert.Empty(t, calls)
}
