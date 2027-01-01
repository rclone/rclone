//go:build cmount && ((linux && cgo) || (darwin && cgo) || (freebsd && cgo) || (openbsd && cgo) || windows)

package cmount

import (
	"context"
	"runtime"
	"testing"

	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/winfsp/cgofuse/fuse"
)

func newTestFS(t *testing.T) *FS {
	t.Helper()
	ctx := context.Background()
	f, err := fs.NewFs(ctx, ":memory:")
	require.NoError(t, err)
	opt := vfscommon.Opt
	v := vfs.New(ctx, f, &opt)
	t.Cleanup(v.Shutdown)
	mopt := mountlib.Opt
	return NewFS(v, &mopt)
}

func TestMknodNonOpenBSD(t *testing.T) {
	if runtime.GOOS == "openbsd" {
		t.Skip("OpenBSD handles Mknod for regular files")
	}
	fsys := newTestFS(t)
	errc := fsys.Mknod("/test.txt", fuse.S_IFREG|0o644, 0)
	assert.Equal(t, -fuse.ENOSYS, errc)
	_, err := fsys.VFS.Stat("/test.txt")
	assert.Error(t, err)
}

func TestMknodRegularFile(t *testing.T) {
	fsys := newTestFS(t)

	// Non-regular file types must be rejected with EOPNOTSUPP.
	assert.Equal(t, -fuse.EOPNOTSUPP, fsys.mknodRegularFile("/pipe", fuse.S_IFIFO|0o644))
	assert.Equal(t, -fuse.EOPNOTSUPP, fsys.mknodRegularFile("/dir", fuse.S_IFDIR|0o755))

	// Missing parent directory returns ENOENT.
	assert.Equal(t, -fuse.ENOENT, fsys.mknodRegularFile("/missing/file.txt", fuse.S_IFREG|0o644))

	// Creating a new regular file succeeds and releases its handle.
	assert.Equal(t, 0, fsys.mknodRegularFile("/created.txt", fuse.S_IFREG|0o644))
	node, err := fsys.VFS.Stat("/created.txt")
	require.NoError(t, err)
	assert.True(t, node.IsFile())
	fsys.mu.Lock()
	for i, h := range fsys.handles {
		assert.Nil(t, h, "handle %d should be released", i)
	}
	fsys.mu.Unlock()

	// Creating an already-existing file returns EEXIST.
	assert.Equal(t, -fuse.EEXIST, fsys.mknodRegularFile("/created.txt", fuse.S_IFREG|0o644))

	// On OpenBSD, Mknod itself delegates to mknodRegularFile.
	if runtime.GOOS == "openbsd" {
		assert.Equal(t, 0, fsys.Mknod("/openbsd.txt", fuse.S_IFREG|0o644, 0))
		node, err := fsys.VFS.Stat("/openbsd.txt")
		require.NoError(t, err)
		assert.True(t, node.IsFile())
	}
}
