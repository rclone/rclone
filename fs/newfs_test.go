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

// TestNewFsRCConnectionString checks that a remote used by an rc call
// can't set options which run a program in its connection string.
func TestNewFsRCConnectionString(t *testing.T) {
	ctx := context.Background()
	rcCtx := fs.WithRCRequest(ctx)
	oldRegistry := fs.Registry
	t.Cleanup(func() { fs.Registry = oldRegistry })
	fs.Register(&fs.RegInfo{
		Name:  "exectest",
		NewFs: mockfs.NewFs,
		Options: []fs.Option{{
			Name: "command",
			Exec: true,
		}, {
			Name: "user",
		}},
	})

	for _, remote := range []string{
		":exectest,command='sh':",
		":exectest,override.metadata_mapper='sh':",
		":exectest,global.password_command='sh':",
	} {
		_, err := fs.NewFs(rcCtx, remote)
		assert.ErrorContains(t, err, "runs a program so can't be set in a remote name used over the rc", remote)
	}

	// There is no terminal to ask questions on over the rc
	for _, remote := range []string{
		":exectest,override.interactive=true:",
		":exectest,global.interactive=true:",
	} {
		_, err := fs.NewFs(rcCtx, remote)
		assert.ErrorContains(t, err, `"interactive" can't be set over the rc`, remote)
	}

	// A name transform which runs a program can't be set over the rc
	for _, remote := range []string{
		":exectest,override.name_transform='command=sh':",
		`:exectest,global.name_transform='"file,prefix=x","COMMAND=sh"':`,
	} {
		_, err := fs.NewFs(rcCtx, remote)
		assert.ErrorContains(t, err, "name_transform", remote)
		assert.ErrorContains(t, err, "runs a program", remote)
	}

	// Other options are allowed over the rc
	_, err := fs.NewFs(rcCtx, ":exectest,user='potato',override.interactive=false,override.name_transform='prefix=x':")
	require.NoError(t, err)

	// Options which run a program are allowed outside the rc
	_, err = fs.NewFs(ctx, ":exectest,command='sh':")
	require.NoError(t, err)
}
