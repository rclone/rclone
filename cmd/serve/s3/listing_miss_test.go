package s3

import (
	"context"
	"io"
	"path"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// missingFromListingFs leaves the object named hidden out of every
// listing, as a listing of a remote taken before an upload finished, or
// an incomplete listing, does. The object itself can be read.
type missingFromListingFs struct {
	fs.Fs
	hidden string
}

func (f *missingFromListingFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := f.Fs.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	var out fs.DirEntries
	for _, entry := range entries {
		if entry.Remote() != f.hidden {
			out = append(out, entry)
		}
	}
	return out, nil
}

// TestObjectMissingFromListing checks that HEAD and GET find an object
// which exists on the remote but which the listing of its directory
// left out.
func TestObjectMissingFromListing(t *testing.T) {
	fstest.Initialise()
	f, _, clean, err := fstest.RandomRemote()
	require.NoError(t, err)
	defer clean()

	putTestObject(t, f, "mybucket", "dir/visible")
	putTestObject(t, f, "mybucket", "dir/hidden")
	minioClient := newMinioClient(t, &missingFromListingFs{Fs: f, hidden: path.Join("mybucket", "dir/hidden")})
	ctx := context.Background()

	_, err = minioClient.StatObject(ctx, "mybucket", "dir/visible", minio.StatObjectOptions{})
	require.NoError(t, err)

	info, err := minioClient.StatObject(ctx, "mybucket", "dir/hidden", minio.StatObjectOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(len("contents")), info.Size)

	obj, err := minioClient.GetObject(ctx, "mybucket", "dir/hidden", minio.GetObjectOptions{})
	require.NoError(t, err)
	data, err := io.ReadAll(obj)
	require.NoError(t, err)
	assert.Equal(t, "contents", string(data))

	opts := minio.GetObjectOptions{}
	require.NoError(t, opts.SetRange(2, 4))
	obj, err = minioClient.GetObject(ctx, "mybucket", "dir/hidden", opts)
	require.NoError(t, err)
	data, err = io.ReadAll(obj)
	require.NoError(t, err)
	assert.Equal(t, "nte", string(data))

	_, err = minioClient.StatObject(ctx, "mybucket", "dir/absent", minio.StatObjectOptions{})
	assert.Equal(t, "NoSuchKey", minio.ToErrorResponse(err).Code)
}
