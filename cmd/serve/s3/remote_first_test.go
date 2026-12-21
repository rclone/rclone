package s3

import (
	"bytes"
	"context"
	"io"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countListFs counts the listings of each directory.
type countListFs struct {
	fs.Fs
	mu    sync.Mutex
	lists map[string]int
}

func (f *countListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	f.mu.Lock()
	f.lists[dir]++
	f.mu.Unlock()
	return f.Fs.List(ctx, dir)
}

// listed returns the number of listings of dir and resets it.
func (f *countListFs) listed(dir string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.lists[dir]
	f.lists[dir] = 0
	return n
}

// TestRemoteFirstNoListing checks that with --vfs-cache-mode off HEAD,
// GET and DELETE of a key read the object from the remote without
// listing its directory, and that the VFS view stays consistent.
//
// The memory backend can't have empty directories, as s3 can't, so
// DELETE needn't list the directory to see if it is now empty.
func TestRemoteFirstNoListing(t *testing.T) {
	fstest.Initialise()
	// Every VFS directory listing is stale, as after --dir-cache-time
	oldDirCacheTime := vfscommon.Opt.DirCacheTime
	vfscommon.Opt.DirCacheTime = fs.Duration(time.Nanosecond)
	t.Cleanup(func() { vfscommon.Opt.DirCacheTime = oldDirCacheTime })
	// A miss asks the VFS only with these, see missNeedsVFS
	exactNames(t)
	ctx := context.Background()
	f, err := fs.NewFs(ctx, ":memory:"+random.String(16))
	require.NoError(t, err)
	require.False(t, f.Features().CanHaveEmptyDirectories)

	putTestObject(t, f, "mybucket", "dir/one")
	putTestObject(t, f, "mybucket", "dir/two")
	putTestObject(t, f, "mybucket", "other/only")
	cf := &countListFs{Fs: f, lists: map[string]int{}}
	minioClient := newMinioClient(t, cf)
	dir := path.Join("mybucket", "dir")

	t.Run("Head", func(t *testing.T) {
		info, err := minioClient.StatObject(ctx, "mybucket", "dir/one", minio.StatObjectOptions{})
		require.NoError(t, err)
		assert.Equal(t, int64(len("contents")), info.Size)
		o, err := f.NewObject(ctx, "mybucket/dir/one")
		require.NoError(t, err)
		assert.Equal(t, o.ModTime(ctx).Unix(), info.LastModified.Unix())
		assert.Equal(t, 0, cf.listed(dir))
	})

	t.Run("Get", func(t *testing.T) {
		obj, err := minioClient.GetObject(ctx, "mybucket", "dir/one", minio.GetObjectOptions{})
		require.NoError(t, err)
		data, err := io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, "contents", string(data))

		opts := minio.GetObjectOptions{}
		require.NoError(t, opts.SetRange(2, 4))
		obj, err = minioClient.GetObject(ctx, "mybucket", "dir/one", opts)
		require.NoError(t, err)
		data, err = io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, "nte", string(data))

		opts = minio.GetObjectOptions{}
		require.NoError(t, opts.SetRange(5, 0))
		obj, err = minioClient.GetObject(ctx, "mybucket", "dir/one", opts)
		require.NoError(t, err)
		data, err = io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, "nts", string(data))
		assert.Equal(t, 0, cf.listed(dir))
	})

	t.Run("Missing", func(t *testing.T) {
		_, err := minioClient.StatObject(ctx, "mybucket", "dir/absent", minio.StatObjectOptions{})
		assert.Equal(t, "NoSuchKey", minio.ToErrorResponse(err).Code)
		_, err = minioClient.StatObject(ctx, "mybucket", "dir", minio.StatObjectOptions{})
		assert.Equal(t, "NoSuchKey", minio.ToErrorResponse(err).Code, "directory")
		obj, err := minioClient.GetObject(ctx, "mybucket", "dir/absent", minio.GetObjectOptions{})
		require.NoError(t, err)
		_, err = io.ReadAll(obj)
		assert.Equal(t, "NoSuchKey", minio.ToErrorResponse(err).Code)
		assert.Equal(t, 0, cf.listed(dir))
	})

	t.Run("Delete", func(t *testing.T) {
		// List the directory into the VFS first, so a stale entry would show
		keys := listKeysWithMinioClient(t, minioClient, "mybucket", minio.ListObjectsOptions{Prefix: "dir/"})
		assert.Equal(t, []string{"dir/one", "dir/two"}, keys)
		cf.listed(dir)

		require.NoError(t, minioClient.RemoveObject(ctx, "mybucket", "dir/one", minio.RemoveObjectOptions{}))
		require.NoError(t, minioClient.RemoveObject(ctx, "mybucket", "dir/absent", minio.RemoveObjectOptions{}))
		assert.Equal(t, 0, cf.listed(dir))
		_, err := f.NewObject(ctx, "mybucket/dir/one")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)

		_, err = minioClient.StatObject(ctx, "mybucket", "dir/one", minio.StatObjectOptions{})
		assert.Equal(t, "NoSuchKey", minio.ToErrorResponse(err).Code)
		keys = listKeysWithMinioClient(t, minioClient, "mybucket", minio.ListObjectsOptions{Prefix: "dir/"})
		assert.Equal(t, []string{"dir/two"}, keys)
	})

	t.Run("DeleteLast", func(t *testing.T) {
		keys := listKeysWithMinioClient(t, minioClient, "mybucket", minio.ListObjectsOptions{})
		assert.Equal(t, []string{"dir/", "other/"}, keys)
		require.NoError(t, minioClient.RemoveObject(ctx, "mybucket", "other/only", minio.RemoveObjectOptions{}))
		assert.Equal(t, 0, cf.listed(path.Join("mybucket", "other")))
		keys = listKeysWithMinioClient(t, minioClient, "mybucket", minio.ListObjectsOptions{})
		assert.Equal(t, []string{"dir/"}, keys)
	})

	t.Run("PutThenHead", func(t *testing.T) {
		contents := []byte("new object")
		_, err := minioClient.PutObject(ctx, "mybucket", "dir/new", bytes.NewReader(contents), int64(len(contents)), minio.PutObjectOptions{
			UserMetadata: map[string]string{"Foo": "bar"},
		})
		require.NoError(t, err)
		cf.listed(dir)

		info, err := minioClient.StatObject(ctx, "mybucket", "dir/new", minio.StatObjectOptions{})
		require.NoError(t, err)
		assert.Equal(t, int64(len(contents)), info.Size)
		assert.Equal(t, "bar", info.UserMetadata["Foo"])

		obj, err := minioClient.GetObject(ctx, "mybucket", "dir/new", minio.GetObjectOptions{})
		require.NoError(t, err)
		data, err := io.ReadAll(obj)
		require.NoError(t, err)
		assert.Equal(t, contents, data)
		assert.Equal(t, 0, cf.listed(dir))
	})
}

// TestRemoteFirstDeleteLastPutThroughServer checks that the directories
// of a key PUT through the server leave the listing when the key is
// deleted. The PUT makes them in the VFS, where they stay as virtual
// entries on a remote which can't have empty directories, unless the
// DELETE removes them.
func TestRemoteFirstDeleteLastPutThroughServer(t *testing.T) {
	fstest.Initialise()
	exactNames(t)
	ctx := context.Background()
	f, err := fs.NewFs(ctx, ":memory:"+random.String(16))
	require.NoError(t, err)
	require.False(t, f.Features().CanHaveEmptyDirectories)
	putTestObject(t, f, "mybucket", "keep")
	putTestObject(t, f, "mybucket", "a/keep")
	c := newMinioClient(t, f)
	for _, key := range []string{"sub/file", "a/b/c/file"} {
		_, err = c.PutObject(ctx, "mybucket", key, bytes.NewReader([]byte("x")), 1, minio.PutObjectOptions{})
		require.NoError(t, err)
		require.NoError(t, c.RemoveObject(ctx, "mybucket", key, minio.RemoveObjectOptions{}))
	}
	keys := listKeysWithMinioClient(t, c, "mybucket", minio.ListObjectsOptions{Recursive: true})
	assert.Equal(t, []string{"a/keep", "keep"}, keys)
	keys = listKeysWithMinioClient(t, c, "mybucket", minio.ListObjectsOptions{})
	assert.ElementsMatch(t, []string{"a/", "keep"}, keys)
}

// exactNames turns off --vfs-case-insensitive and Unicode normalization
// for the test, as they are on by default on some systems.
func exactNames(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	oldNorm, oldCase := ci.NoUnicodeNormalization, vfscommon.Opt.CaseInsensitive
	ci.NoUnicodeNormalization, vfscommon.Opt.CaseInsensitive = true, false
	t.Cleanup(func() { ci.NoUnicodeNormalization, vfscommon.Opt.CaseInsensitive = oldNorm, oldCase })
}

// TestRemoteFirstMissAsksVFS checks that with --vfs-case-insensitive a
// key which the remote does not have exactly is still found through
// the VFS, for HEAD, GET and DELETE.
func TestRemoteFirstMissAsksVFS(t *testing.T) {
	fstest.Initialise()
	exactNames(t)
	vfscommon.Opt.CaseInsensitive = true
	ctx := context.Background()
	f, err := fs.NewFs(ctx, ":memory:"+random.String(16))
	require.NoError(t, err)
	putTestObject(t, f, "mybucket", "dir/one")
	c := newMinioClient(t, f)

	_, err = c.StatObject(ctx, "mybucket", "dir/ONE", minio.StatObjectOptions{})
	require.NoError(t, err)
	obj, err := c.GetObject(ctx, "mybucket", "dir/ONE", minio.GetObjectOptions{})
	require.NoError(t, err)
	_, err = io.ReadAll(obj)
	require.NoError(t, err)
	require.NoError(t, c.RemoveObject(ctx, "mybucket", "dir/ONE", minio.RemoveObjectOptions{}))
	_, err = f.NewObject(ctx, "mybucket/dir/one")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
}
