// Regression test for #8188: HEAD/GET during the VFS writeback window.

package s3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const writebackBucket = "test"

// newWritebackServer serves a local directory with the bucket
// writebackBucket, caching writes and holding them in the VFS write-back
// window for longer than any test runs. It returns the backing remote
// and a client.
func newWritebackServer(t *testing.T) (fs.Fs, *minio.Client) {
	fstest.Initialise()
	ctx := context.Background()
	f, err := fs.NewFs(ctx, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, f.Mkdir(ctx, writebackBucket))

	keyid := random.String(16)
	keysec := random.String(16)
	opt := Opt
	opt.AuthKey = []string{fmt.Sprintf("%s,%s", keyid, keysec)}
	opt.HTTP.ListenAddr = []string{endpoint}

	vfsOpt := vfscommon.Opt
	vfsOpt.CacheMode = vfscommon.CacheModeWrites
	vfsOpt.WriteBack = fs.Duration(2 * time.Minute)

	w, err := newServer(ctx, f, &opt, &vfsOpt, &proxy.Opt)
	require.NoError(t, err)
	go func() { _ = w.Serve() }()
	t.Cleanup(func() { _ = w.Shutdown() })

	u, err := url.Parse(w.server.URLs()[0])
	require.NoError(t, err)
	client, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(keyid, keysec, ""),
		Secure: false,
	})
	require.NoError(t, err)
	return f, client
}

// TestHeadGetDuringWriteback uploads an object and immediately HEADs and GETs it
// while it is still in the VFS write-back window — i.e. before the dirty file is
// flushed to the backing remote, so node.DirEntry() is still nil. Previously
// HeadObject/GetObject returned a spurious 404 (KeyNotFound) in that window even
// though ListBucket already reported the object. A long --vfs-write-back keeps
// the window open deterministically. Regression test for #8188.
func TestHeadGetDuringWriteback(t *testing.T) {
	ctx := context.Background()
	_, client := newWritebackServer(t)

	const object = "writeback.txt"
	want := []byte("hello writeback window")
	_, err := client.PutObject(ctx, writebackBucket, object, bytes.NewReader(want), int64(len(want)), minio.PutObjectOptions{})
	require.NoError(t, err)

	// HEAD must not 404 while the object is still being written back.
	info, err := client.StatObject(ctx, writebackBucket, object, minio.StatObjectOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(len(want)), info.Size)

	// GET must return the body from the VFS cache, not 404.
	rc, err := client.GetObject(ctx, writebackBucket, object, minio.GetObjectOptions{})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, want, got)
}

// TestDeleteOverwriteDuringWriteback overwrites an object already on the
// backing remote and deletes it while the new version is still in the VFS
// write-back window. The PUT renames its upload onto the key, which used to
// drop the VFS's record of the remote object, so the DELETE left it on the
// remote and it came back with the next listing.
func TestDeleteOverwriteDuringWriteback(t *testing.T) {
	ctx := context.Background()
	f, client := newWritebackServer(t)

	const key = "overwritten.txt"
	remote := writebackBucket + "/" + key
	_, err := f.Put(ctx, bytes.NewReader([]byte("old")), object.NewStaticObjectInfo(remote, time.Now(), 3, true, nil, nil))
	require.NoError(t, err)
	_, err = client.StatObject(ctx, writebackBucket, key, minio.StatObjectOptions{})
	require.NoError(t, err)

	want := []byte("new contents")
	_, err = client.PutObject(ctx, writebackBucket, key, bytes.NewReader(want), int64(len(want)), minio.PutObjectOptions{})
	require.NoError(t, err)
	require.NoError(t, client.RemoveObject(ctx, writebackBucket, key, minio.RemoveObjectOptions{}))

	_, err = f.NewObject(ctx, remote)
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the deleted object is still on the remote")
}
