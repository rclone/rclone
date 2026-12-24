package fs

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// When no override/global keys exist, ctx must be returned unchanged.
func TestAddConfigToContext_NoChanges(t *testing.T) {
	ctx := context.Background()
	newCtx, err := addConfigToContext(ctx, "unit-test", configmap.Simple{})
	require.NoError(t, err)
	assert.Equal(t, newCtx, ctx)
}

// A single override.key must create a new ctx, but leave the
// background ctx untouched.
func TestAddConfigToContext_OverrideOnly(t *testing.T) {
	override := configmap.Simple{
		"override.user_agent": "potato",
	}
	ctx := context.Background()
	globalCI := GetConfig(ctx)
	original := globalCI.UserAgent
	newCtx, err := addConfigToContext(ctx, "unit-test", override)
	require.NoError(t, err)
	assert.NotEqual(t, newCtx, ctx)
	assert.Equal(t, original, globalCI.UserAgent)
	ci := GetConfig(newCtx)
	assert.Equal(t, "potato", ci.UserAgent)
}

// A single global.key must create a new ctx and update the
// background/global config.
func TestAddConfigToContext_GlobalOnly(t *testing.T) {
	global := configmap.Simple{
		"global.user_agent": "potato2",
	}
	ctx := context.Background()
	globalCI := GetConfig(ctx)
	original := globalCI.UserAgent
	defer func() {
		globalCI.UserAgent = original
	}()
	newCtx, err := addConfigToContext(ctx, "unit-test", global)
	require.NoError(t, err)
	assert.NotEqual(t, newCtx, ctx)
	assert.Equal(t, "potato2", globalCI.UserAgent)
	ci := GetConfig(newCtx)
	assert.Equal(t, "potato2", ci.UserAgent)
}

// When the ctx is marked as a remote control (rc) request, a global.key must
// apply to the backend's own ctx but must NOT change the process-wide config.
func TestAddConfigToContext_GlobalFromRC(t *testing.T) {
	global := configmap.Simple{
		"global.user_agent": "potato3",
	}
	ctx := WithRCRequest(context.Background())
	globalCI := GetConfig(ctx)
	original := globalCI.UserAgent
	defer func() {
		globalCI.UserAgent = original
	}()
	newCtx, err := addConfigToContext(ctx, "unit-test", global)
	require.NoError(t, err)
	assert.NotEqual(t, newCtx, ctx)
	// The process-wide config must be untouched
	assert.Equal(t, original, globalCI.UserAgent)
	// but the backend's own ctx still gets the value
	ci := GetConfig(newCtx)
	assert.Equal(t, "potato3", ci.UserAgent)
}

// Counts of zero or less in override and global keys must be raised
// to 1, as they are on the command line.
func TestAddConfigToContext_BadCounts(t *testing.T) {
	for _, prefix := range []string{"override.", "global."} {
		for _, value := range []string{"0", "-1"} {
			t.Run(prefix+value, func(t *testing.T) {
				globalCI := GetConfig(context.Background())
				original := *globalCI
				defer func() {
					*globalCI = original
				}()
				config := configmap.Simple{
					prefix + "transfers":         value,
					prefix + "checkers":          value,
					prefix + "low_level_retries": value,
					prefix + "retries":           value,
				}
				newCtx, err := addConfigToContext(context.Background(), "unit-test", config)
				require.NoError(t, err)
				ci := GetConfig(newCtx)
				assert.Equal(t, 1, ci.Transfers)
				assert.Equal(t, 1, ci.Checkers)
				assert.Equal(t, 1, ci.LowLevelRetries)
				assert.Equal(t, 1, ci.Retries)
				if prefix == "global." {
					assert.Equal(t, 1, globalCI.Transfers)
					assert.Equal(t, 1, globalCI.Checkers)
				}
			})
		}
	}

	// Invalid combinations must be refused
	_, err := addConfigToContext(context.Background(), "unit-test", configmap.Simple{
		"override.compare_dest": "a:",
		"override.copy_dest":    "b:",
	})
	assert.ErrorContains(t, err, "compare-dest")

	// An invalid global combination leaves the global config alone
	globalCI := GetConfig(context.Background())
	original := *globalCI
	defer func() {
		*globalCI = original
	}()
	globalCI.CopyDest = []string{"b:"}
	_, err = addConfigToContext(context.Background(), "unit-test", configmap.Simple{
		"global.compare_dest": "a:",
		"override.copy_dest":  "",
	})
	assert.ErrorContains(t, err, "compare-dest")
	assert.Empty(t, globalCI.CompareDest)
}
