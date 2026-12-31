package mountlib

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/stretchr/testify/require"
)

func TestMountRcListWhileOpeningRemote(t *testing.T) {
	const mountType = "test-list-while-opening"
	AddRc(mountType, func(*vfs.VFS, string, *Options) (<-chan error, func() error, string, error) {
		panic("mount should not be called if opening the remote failed")
	})
	t.Cleanup(func() {
		mountMu.Lock()
		defer mountMu.Unlock()
		delete(mountFns, mountType)
	})

	openErr := errors.New("failed to open remote")
	oldRegistry := fs.Registry
	t.Cleanup(func() { fs.Registry = oldRegistry })
	fs.Registry = append(fs.Registry, &fs.RegInfo{
		Name: "mounttestslow",
		NewFs: func(ctx context.Context, _ string, _ string, _ configmap.Mapper) (fs.Fs, error) {
			// Keep the remote pending until an independent RC call completes.
			listed := make(chan error, 1)
			go func() {
				_, err := listMountsRc(ctx, nil)
				listed <- err
			}()
			select {
			case err := <-listed:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("mount/listmounts blocked while mount/mount was opening a remote")
			}
			return nil, openErr
		},
	})

	_, err := mountRc(t.Context(), rc.Params{"mountType": mountType, "fs": ":mounttestslow:", "mountPoint": "test"})
	require.ErrorIs(t, err, openErr)
}
