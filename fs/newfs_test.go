package fs_test

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewFs(t *testing.T) {
	ctx := context.Background()

	// Register mockfs temporarily
	oldRegistry := fs.Registry
	mockfs.Register()
	defer func() {
		fs.Registry = oldRegistry
	}()

	f1, err := fs.NewFs(ctx, ":mockfs:/tmp")
	require.NoError(t, err)
	assert.Equal(t, ":mockfs", f1.Name())
	assert.Equal(t, "/tmp", f1.Root())

	assert.Equal(t, ":mockfs:/tmp", fs.ConfigString(f1))

	f2, err := fs.NewFs(ctx, ":mockfs,potato:/tmp")
	require.NoError(t, err)
	assert.Equal(t, ":mockfs{S_NHG}", f2.Name())
	assert.Equal(t, "/tmp", f2.Root())

	assert.Equal(t, ":mockfs{S_NHG}:/tmp", fs.ConfigString(f2))
	assert.Equal(t, ":mockfs,potato='true':/tmp", fs.ConfigStringFull(f2))

	f3, err := fs.NewFs(ctx, ":mockfs,potato='true':/tmp")
	require.NoError(t, err)
	assert.Equal(t, ":mockfs{S_NHG}", f3.Name())
	assert.Equal(t, "/tmp", f3.Root())

	assert.Equal(t, ":mockfs{S_NHG}:/tmp", fs.ConfigString(f3))
	assert.Equal(t, ":mockfs,potato='true':/tmp", fs.ConfigStringFull(f3))

	// Check that the overrides work
	globalCI := fs.GetConfig(ctx)
	original := globalCI.UserAgent
	defer func() {
		globalCI.UserAgent = original
	}()

	f4, err := fs.NewFs(ctx, ":mockfs,global.user_agent='julian':/tmp")
	require.NoError(t, err)
	assert.Equal(t, ":mockfs", f4.Name())
	assert.Equal(t, "/tmp", f4.Root())

	assert.Equal(t, ":mockfs:/tmp", fs.ConfigString(f4))
	assert.Equal(t, ":mockfs:/tmp", fs.ConfigStringFull(f4))

	assert.Equal(t, "julian", globalCI.UserAgent)
}

// TestNewFsWritten checks that a backend saving config while running
// must have the option marked Written, but the config wizard needn't.
func TestNewFsWritten(t *testing.T) {
	ctx := context.Background()
	oldRegistry := fs.Registry
	t.Cleanup(func() { fs.Registry = oldRegistry })
	fs.Register(&fs.RegInfo{
		Name: "writtentest",
		// Saves the config key named by the root
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			m.Set(root, "value")
			return mockfs.NewFs(ctx, name, root, m)
		},
		Options: []fs.Option{{
			Name:    "token",
			Written: true,
		}, {
			Name: "user",
		}},
	})

	_, err := fs.NewFs(ctx, ":writtentest:token")
	require.NoError(t, err)
	assert.Panics(t, func() {
		_, _ = fs.NewFs(ctx, ":writtentest:user")
	})

	// The config map for the config wizard may save any option
	_, _, _, m, err := fs.ConfigFs(":writtentest:")
	require.NoError(t, err)
	m.Set("user", "value")
}
