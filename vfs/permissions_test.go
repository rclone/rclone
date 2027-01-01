package vfs

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putPermissionObject puts an object with the given name into the memory fs.
func putPermissionObject(ctx context.Context, t *testing.T, f fs.Fs, name string) fs.Object {
	t.Helper()
	contents := "hello, permissions"
	obji := object.NewStaticObjectInfo(name, time.Now(), int64(len(contents)), true, nil, nil)
	obj, err := f.Put(ctx, strings.NewReader(contents), obji)
	require.NoError(t, err)
	return obj
}

// setPermMeta sets metadata on an object via the optional SetMetadataer
// interface.
func setPermMeta(ctx context.Context, t *testing.T, obj fs.Object, meta fs.Metadata) {
	t.Helper()
	do, ok := obj.(fs.SetMetadataer)
	require.True(t, ok, "object should support SetMetadata")
	require.NoError(t, do.SetMetadata(ctx, meta))
}

// asFile stats a VFS node at path and returns it as a *File.
func asFile(t *testing.T, vfs *VFS, name string) *File {
	t.Helper()
	node, err := vfs.Stat(name)
	require.NoError(t, err)
	file, ok := node.(*File)
	require.True(t, ok)
	return file
}

// TestVFSPermissionsInMetadata checks that when --vfs-permissions is enabled
// the file mode, uid and gid are read from and written to object metadata.
func TestVFSPermissionsInMetadata(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	f, err := memory.NewFs(ctx, "memory", ":memory:", configmap.Simple{})
	require.NoError(t, err)

	obj := putPermissionObject(ctx, t, f, "permfile")
	setPermMeta(ctx, t, obj, fs.Metadata{
		"mode":   "100755",
		"uid":    "500",
		"gid":    "501",
		"potato": "existing",
	})

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		DirPerms:    0o700,
		UID:         1000,
		GID:         1001,
		// buffer the permission writes so we can observe that they are
		// applied locally before being written back
		WriteBack: fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	file := asFile(t, vfs, "permfile")
	assert.Equal(t, os.FileMode(0o755), file.Mode())
	assert.Equal(t, uint32(500), file.UID())
	assert.Equal(t, uint32(501), file.GID())

	// chmod applies the new mode to the in-memory permissions immediately,
	// so it is visible locally at once...
	require.NoError(t, vfs.Chmod("permfile", 0o600))
	file = asFile(t, vfs, "permfile")
	assert.Equal(t, os.FileMode(0o600), file.Mode())

	// ...but it is only written to the object metadata on a flush
	meta, err := fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "100755", meta["mode"])

	// flush writes the buffered permission change back to the object
	assert.Equal(t, 1, vfs.FlushPermissions())

	// chmod must preserve pre-existing user metadata
	meta, err = fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "existing", meta["potato"])
	assert.Equal(t, "100600", meta["mode"])

	// chown writes the new uid/gid to the object metadata on a flush,
	// leaving the mode and other user metadata untouched
	require.NoError(t, vfs.Chown("permfile", 777, 888))
	file = asFile(t, vfs, "permfile")
	assert.Equal(t, uint32(777), file.UID())
	assert.Equal(t, uint32(888), file.GID())
	assert.Equal(t, 1, vfs.FlushPermissions())
	meta, err = fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "777", meta["uid"])
	assert.Equal(t, "888", meta["gid"])
	assert.Equal(t, "existing", meta["potato"])
	assert.Equal(t, "100600", meta["mode"])
}

// TestVFSPermissionsBackwardCompat checks that without --vfs-permissions the
// metadata is ignored and the default permissions are used, even when the
// object has permission metadata.
func TestVFSPermissionsBackwardCompat(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	f, err := memory.NewFs(ctx, "memory", ":memory:", configmap.Simple{})
	require.NoError(t, err)

	obj := putPermissionObject(ctx, t, f, "permfile_bc")
	setPermMeta(ctx, t, obj, fs.Metadata{"mode": "100755", "uid": "500", "gid": "501"})

	opt := &vfscommon.Options{
		Permissions: false,
		FilePerms:   0o600,
		UID:         1000,
		GID:         1001,
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	file := asFile(t, vfs, "permfile_bc")
	assert.Equal(t, os.FileMode(0o600), file.Mode())
	assert.Equal(t, uint32(1000), file.UID())
	assert.Equal(t, uint32(1001), file.GID())

	// with permissions disabled, chmod is unsupported
	assert.Equal(t, ENOSYS, vfs.Chmod("permfile_bc", 0o600))
}

// TestVFSPermissionsCoalesce checks that multiple chmods before a flush are
// coalesced into a single write of the final value.
func TestVFSPermissionsCoalesce(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	f, err := memory.NewFs(ctx, "memory", ":memory:", configmap.Simple{})
	require.NoError(t, err)

	obj := putPermissionObject(ctx, t, f, "coalesce")
	setPermMeta(ctx, t, obj, fs.Metadata{"mode": "100644"})

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		UID:         1000,
		GID:         1001,
		WriteBack:   fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	// Two chmods before a flush should end up as a single write of the
	// final value.
	require.NoError(t, vfs.Chmod("coalesce", 0o600))
	require.NoError(t, vfs.Chmod("coalesce", 0o604))
	assert.Equal(t, 1, vfs.FlushPermissions())

	file := asFile(t, vfs, "coalesce")
	meta, err := fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "100604", meta["mode"])
}

// TestVFSPermissionsOnlyChangedKeys checks that a chmod only writes the mode
// key and a chown only writes the uid and gid keys, leaving the other metadata
// untouched.
func TestVFSPermissionsOnlyChangedKeys(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	f, err := memory.NewFs(ctx, "memory", ":memory:", configmap.Simple{})
	require.NoError(t, err)

	obj := putPermissionObject(ctx, t, f, "keys")
	setPermMeta(ctx, t, obj, fs.Metadata{
		"mode": "100755", "uid": "500", "gid": "501", "potato": "existing",
	})

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		UID:         1000,
		GID:         1001,
		WriteBack:   fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	// chmod only changes the mode, leaving uid and gid alone
	require.NoError(t, vfs.Chmod("keys", 0o600))
	assert.Equal(t, 1, vfs.FlushPermissions())
	file := asFile(t, vfs, "keys")
	meta, err := fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "100600", meta["mode"])
	assert.Equal(t, "500", meta["uid"])
	assert.Equal(t, "501", meta["gid"])
	assert.Equal(t, "existing", meta["potato"])

	// chown only changes uid and gid, leaving the mode alone
	require.NoError(t, vfs.Chown("keys", 777, 888))
	assert.Equal(t, 1, vfs.FlushPermissions())
	meta, err = fs.GetMetadata(ctx, file.o)
	require.NoError(t, err)
	assert.Equal(t, "100600", meta["mode"])
	assert.Equal(t, "777", meta["uid"])
	assert.Equal(t, "888", meta["gid"])
	assert.Equal(t, "existing", meta["potato"])
}

// TestVFSPermissionsFreshWriteFlush checks that a permission change made while
// a file is being written is persisted once the object materializes.
func TestVFSPermissionsFreshWriteFlush(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	f, err := memory.NewFs(ctx, "memory", ":memory:", configmap.Simple{})
	require.NoError(t, err)

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		UID:         1000,
		GID:         1001,
		WriteBack:   fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	// Create a brand new file so its object is not on the remote yet.
	contents := "hello, fresh"
	handle, err := vfs.Create("fresh")
	require.NoError(t, err)
	_, err = handle.Write([]byte(contents))
	require.NoError(t, err)

	// chmod while the file is being written should succeed and be visible
	// locally immediately.
	require.NoError(t, vfs.Chmod("fresh", 0o600))
	assert.Equal(t, os.FileMode(0o600), asFile(t, vfs, "fresh").Mode())

	// The file has not been uploaded yet so the remote object doesn't exist
	// and the pending mode is still buffered.
	_, err = f.NewObject(ctx, "fresh")
	require.Error(t, err)

	// Closing the handle uploads the file and flushes the pending mode.
	err = handle.Close()
	require.NoError(t, err)

	obj, err := f.NewObject(ctx, "fresh")
	require.NoError(t, err)
	meta, err := fs.GetMetadata(ctx, obj)
	require.NoError(t, err)
	assert.Equal(t, "100600", meta["mode"])
}

// replaceMetadataObject wraps an object.MemoryObject (which is an fs.Object
// with Metadata support) but replaces the whole metadata map in SetMetadata
// rather than merging per-key. This models backends (and SetMetadataer
// implementations) whose SetMetadata doesn't merge into existing metadata.
type replaceMetadataObject struct {
	*object.MemoryObject
	metadata fs.Metadata // full metadata map, replace semantics on SetMetadata
	setErr   error       // if set, SetMetadata returns this error
}

var _ fs.Object = (*replaceMetadataObject)(nil)
var _ fs.Metadataer = (*replaceMetadataObject)(nil)
var _ fs.SetMetadataer = (*replaceMetadataObject)(nil)

func (o *replaceMetadataObject) Metadata(ctx context.Context) (fs.Metadata, error) {
	return o.metadata, nil
}

func (o *replaceMetadataObject) SetMetadata(ctx context.Context, metadata fs.Metadata) error {
	if o.setErr != nil {
		return o.setErr
	}
	o.metadata = metadata
	return nil
}

// TestVFSPermissionsFlushMergesMetadata checks that flushing a permission
// change through the VFS preserves unrelated metadata even when the object's
// SetMetadata replaces the whole metadata map. The pending keys must be merged
// into the existing metadata before the write.
func TestVFSPermissionsFlushMergesMetadata(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	fMock, err := mockfs.NewFs(ctx, "mock", "root", nil)
	require.NoError(t, err)
	f := fMock.(*mockfs.Fs)

	obj := &replaceMetadataObject{
		MemoryObject: object.NewMemoryObject("permfile", time.Now(), []byte("hello, permissions")),
		metadata: fs.Metadata{
			"mode":   "100644",
			"potato": "existing",
		},
	}
	f.AddObject(obj)

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		DirPerms:    0o700,
		UID:         1000,
		GID:         1001,
		WriteBack:   fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	file := asFile(t, vfs, "permfile")
	require.NoError(t, vfs.Chmod("permfile", 0o600))
	assert.Equal(t, 1, vfs.FlushPermissions())

	// The mode change was written back and the unrelated metadata survived
	// even though SetMetadata replaced the whole map.
	meta, err := fs.GetMetadata(ctx, file.DirEntry())
	require.NoError(t, err)
	assert.Equal(t, "100600", meta["mode"])
	assert.Equal(t, "existing", meta["potato"])
}

// TestVFSPermissionsFlushErrorNotImplemented checks that when the object
// refuses SetMetadata with fs.ErrorNotImplemented the pending keys are
// dropped without erroring the flush (the change can't be persisted).
func TestVFSPermissionsFlushErrorNotImplemented(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	fMock, err := mockfs.NewFs(ctx, "mock", "root", nil)
	require.NoError(t, err)
	f := fMock.(*mockfs.Fs)

	obj := &replaceMetadataObject{
		MemoryObject: object.NewMemoryObject("permfile", time.Now(), []byte("hello, permissions")),
		metadata: fs.Metadata{
			"mode": "100644",
		},
		setErr: fs.ErrorNotImplemented,
	}
	f.AddObject(obj)

	opt := &vfscommon.Options{
		Permissions: true,
		FilePerms:   0o600,
		DirPerms:    0o700,
		UID:         1000,
		GID:         1001,
		WriteBack:   fs.Duration(10 * time.Second),
	}
	vfs := New(ctx, f, opt)
	t.Cleanup(func() { vfs.Shutdown() })

	require.NoError(t, vfs.Chmod("permfile", 0o600))
	// Flush drops the pending keys for the permanent failure so the work is
	// completed, and nothing remains queued afterwards.
	assert.Equal(t, 1, vfs.FlushPermissions())
	assert.Equal(t, 0, vfs.FlushPermissions())
	// the object's metadata was not changed because SetMetadata refused
	meta, err := fs.GetMetadata(ctx, obj)
	require.NoError(t, err)
	assert.Equal(t, "100644", meta["mode"])
}

// TestVFSPermissionsInMetadataIntegration checks the permission metadata
// round-trips through an Fs which supports the metadata framework.
//
// This is an integration test which runs on all the backends in the test
// matrix so it must be prepared to run on backends with limited functionality
// - backends which can't do metadata are skipped.
func TestVFSPermissionsInMetadataIntegration(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	// --vfs-permissions implies --metadata, so enable it on this context too
	// for the read-back to include the permission keys on backends (like
	// drive) which only surface metadata fields when --metadata is set.
	ci.Metadata = true
	opt := vfscommon.Opt
	opt.Permissions = true
	r, vfs := newTestVFSOpt(t, &opt)
	features := r.Fremote.Features()
	if !features.ReadMetadata || !features.WriteMetadata {
		t.Skip("backend doesn't support metadata")
	}
	if features.IsLocal && runtime.GOOS == "windows" {
		t.Skip("local backend on Windows does not honour POSIX chmod, so the mode round-trip can't be verified")
	}

	// Write a file and read back the permission metadata it has (an
	// object which was uploaded by rclone may have a mode already).
	r.WriteObject(ctx, "permfile", "contents", time.Now())
	file, err := vfs.Stat("permfile")
	require.NoError(t, err)
	_ = file

	// chmod writes the new mode to the object metadata after a flush.
	require.NoError(t, vfs.Chmod("permfile", 0o600))
	assert.Equal(t, 1, vfs.FlushPermissions())

	// The remote object now carries the new mode - fetch it fresh from
	// the backend (the VFS may hold a different instance which cached
	// the pre-chmod metadata).
	obj, err := r.Fremote.NewObject(ctx, "permfile")
	require.NoError(t, err)
	meta, err := fs.GetMetadata(ctx, obj)
	require.NoError(t, err)
	perms, found, err := fs.PermissionsFromMetadata(meta)
	require.NoError(t, err)
	require.True(t, found, "permissions not found in metadata after chmod")
	assert.Equal(t, os.FileMode(0o100600), perms.Mode, "mode not written to metadata")
}
