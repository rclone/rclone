//go:build cmount && ((linux && cgo) || (darwin && cgo) || (freebsd && cgo) || (openbsd && cgo) || windows)

package cmount

import (
	"fmt"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/winfsp/cgofuse/fuse"
)

func TestDirectIO(t *testing.T) {
	ctx := t.Context()
	f, err := fs.NewFs(ctx, t.TempDir())
	require.NoError(t, err)
	vfsOpt := vfscommon.Opt
	vfsOpt.CacheMode = vfscommon.CacheModeWrites
	VFS := vfs.New(ctx, f, &vfsOpt)
	defer VFS.Shutdown()

	for _, directIO := range []bool{false, true} {
		t.Run(fmt.Sprintf("DirectIO=%v", directIO), func(t *testing.T) {
			fsys := NewFS(VFS, &mountlib.Options{DirectIO: directIO})
			path := fmt.Sprintf("/file-%v", directIO)

			fi := fuse.FileInfo_t{Flags: fuse.O_RDWR | fuse.O_CREAT}
			require.Equal(t, 0, fsys.CreateEx(path, 0666, &fi))
			assert.Equal(t, directIO, fi.DirectIo, "CreateEx")
			require.Equal(t, 0, fsys.Release(path, fi.Fh))

			fi = fuse.FileInfo_t{Flags: fuse.O_RDONLY}
			require.Equal(t, 0, fsys.OpenEx(path, &fi))
			assert.Equal(t, directIO, fi.DirectIo, "OpenEx")
			require.Equal(t, 0, fsys.Release(path, fi.Fh))
		})
	}
}
