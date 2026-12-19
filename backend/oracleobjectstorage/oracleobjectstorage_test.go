//go:build !plan9 && !solaris && !js

package oracleobjectstorage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oracle/oci-go-sdk/v65/objectstorage"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/lib/readers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName:  "TestOracleObjectStorage:",
		TiersToTest: []string{"standard", "archive"},
		NilObject:   (*Object)(nil),
		ChunkedUpload: fstests.ChunkedUploadConfig{
			MinChunkSize: minChunkSize,
		},
	})
}

func TestIsZeroLength(t *testing.T) {
	newFile := func(contents string) *os.File {
		file, err := os.CreateTemp(t.TempDir(), "stream")
		require.NoError(t, err)
		_, err = file.WriteString(contents)
		require.NoError(t, err)
		_, err = file.Seek(0, io.SeekStart)
		require.NoError(t, err)
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	closedFile := newFile("")
	require.NoError(t, closedFile.Close())

	for _, test := range []struct {
		name         string
		in           io.Reader
		want         bool
		wantContents string
	}{
		{name: "EmptyBuffer", in: bytes.NewBuffer(nil), want: true},
		{name: "NonEmptyBuffer", in: bytes.NewBufferString("contents"), want: false},
		{name: "EmptyBytesReader", in: bytes.NewReader(nil), want: true},
		{name: "NonEmptyBytesReader", in: bytes.NewReader([]byte("contents")), want: false},
		{name: "EmptyStringsReader", in: strings.NewReader(""), want: true},
		{name: "NonEmptyStringsReader", in: strings.NewReader("contents"), want: false},
		{name: "EmptyBufferedStream", in: bufio.NewReader(io.TeeReader(bytes.NewReader(nil), io.Discard)), want: true},
		{name: "NonEmptyBufferedStream", in: bufio.NewReader(io.TeeReader(bytes.NewBufferString("contents"), io.Discard)), want: false, wantContents: "contents"},
		{name: "BufferedStreamError", in: bufio.NewReader(readers.ErrorReader{Err: errors.New("stream error")}), want: false},
		{name: "EmptyFile", in: newFile(""), want: true},
		{name: "NonEmptyFile", in: newFile("contents"), want: false},
		{name: "ClosedFile", in: closedFile, want: false},
		{name: "OpaqueEmptyStream", in: io.TeeReader(bytes.NewReader(nil), io.Discard), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, isZeroLength(test.in))
			if test.wantContents != "" {
				contents, err := io.ReadAll(test.in)
				require.NoError(t, err)
				assert.Equal(t, test.wantContents, string(contents))
			}
		})
	}
}

func gz(t *testing.T, s string) string {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(s))
	require.NoError(t, err)
	err = zw.Close()
	require.NoError(t, err)
	return buf.String()
}

func md5sum(t *testing.T, s string) string {
	hash := md5.Sum([]byte(s))
	return fmt.Sprintf("%x", hash)
}

// InternalTestGzipEncoding tests that a file uploaded with
// Content-Encoding: gzip can be downloaded with and without
// decompression.
func (f *Fs) InternalTestGzipEncoding(t *testing.T) {
	ctx := context.Background()
	original := random.String(1000)
	contents := gz(t, original)
	item := fstest.NewItem("test-gzip-encoding", contents, fstest.Time("2001-05-06T04:05:06.499999999Z"))
	obj := fstests.PutTestContentsMetadata(ctx, t, f, &item, true, contents, true, "text/plain", nil, &fs.HTTPOption{Key: "Content-Encoding", Value: "gzip"})
	defer func() {
		assert.NoError(t, obj.Remove(ctx))
	}()
	o := obj.(*Object)

	checkDownload := func(wantContents string, wantSize int64, wantHash string) {
		gotContents := fstests.ReadObject(ctx, t, o, -1)
		assert.Equal(t, wantContents, gotContents)
		assert.Equal(t, wantSize, o.Size())
		gotHash, err := o.Hash(ctx, hash.MD5)
		require.NoError(t, err)
		assert.Equal(t, wantHash, gotHash)
	}

	t.Run("NoDecompress", func(t *testing.T) {
		checkDownload(contents, int64(len(contents)), md5sum(t, contents))
	})
	t.Run("Decompress", func(t *testing.T) {
		f.opt.Decompress = true
		defer func() {
			f.opt.Decompress = false
		}()
		checkDownload(original, -1, "")
	})
}

// InternalTestPurgeBatches tests purging more objects than fit in one batch.
func (f *Fs) InternalTestPurgeBatches(t *testing.T) {
	ctx := context.Background()
	const (
		dir               = "purge-batches"
		objectCount       = 1001
		uploadConcurrency = 16
	)
	defer func() { _ = f.Purge(ctx, dir) }()
	jobs := make(chan int)
	errs := make(chan error, objectCount)
	var wg sync.WaitGroup
	for range uploadConcurrency {
		wg.Go(func() {
			for i := range jobs {
				remote := fmt.Sprintf("%s/%04d", dir, i)
				src := object.NewStaticObjectInfo(remote, time.Time{}, 0, true, nil, f)
				_, err := f.Put(ctx, bytes.NewReader(nil), src)
				if err != nil {
					errs <- err
				}
			}
		})
	}
	for i := range objectCount {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.NoError(t, f.Purge(ctx, dir))
	entries, err := f.List(ctx, dir)
	if f.opt.DirectoryMarkers {
		require.ErrorIs(t, err, fs.ErrorDirNotFound)
		return
	}
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// InternalTestPurgeDirectoryMarkers tests purging directory marker objects.
func (f *Fs) InternalTestPurgeDirectoryMarkers(t *testing.T) {
	ctx := context.Background()
	const dir = "purge-directory-markers"
	bucketName, directory := f.split(dir)
	objectNames := []string{
		directory + "/",
		directory + "/child/",
		directory + "/child/object",
	}
	defer func() { _ = f.Purge(ctx, dir) }()
	for _, objectName := range objectNames {
		req := objectstorage.PutObjectRequest{
			NamespaceName: new(f.opt.Namespace),
			BucketName:    new(bucketName),
			ObjectName:    new(objectName),
			PutObjectBody: io.NopCloser(bytes.NewReader(nil)),
		}
		err := f.pacer.Call(func() (bool, error) {
			resp, err := f.srv.PutObject(ctx, req)
			return shouldRetry(ctx, resp.HTTPResponse(), err)
		})
		require.NoError(t, err)
	}
	// Use the SDK directly because normal OOS listings hide directory markers.
	listObjectNames := func() []string {
		req := objectstorage.ListObjectsRequest{
			NamespaceName: new(f.opt.Namespace),
			BucketName:    new(bucketName),
			Prefix:        new(directory + "/"),
		}
		var resp objectstorage.ListObjectsResponse
		err := f.pacer.Call(func() (bool, error) {
			var err error
			resp, err = f.srv.ListObjects(ctx, req)
			return shouldRetry(ctx, resp.HTTPResponse(), err)
		})
		require.NoError(t, err)
		names := make([]string, 0, len(resp.Objects))
		for _, object := range resp.Objects {
			names = append(names, *object.Name)
		}
		return names
	}
	assert.ElementsMatch(t, objectNames, listObjectNames())
	require.NoError(t, f.Purge(ctx, dir))
	assert.Empty(t, listObjectNames())
}

// InternalTestDirectoryMarkersConcurrentCreation tests concurrent uploads to a new directory.
func (f *Fs) InternalTestDirectoryMarkersConcurrentCreation(t *testing.T) {
	if !f.opt.DirectoryMarkers {
		return
	}
	ctx := context.Background()
	const (
		dir       = "concurrent-directory-markers"
		fileCount = 16
	)
	defer func() { _ = f.Purge(ctx, dir) }()
	start := make(chan struct{})
	errs := make(chan error, fileCount)
	var wg sync.WaitGroup
	for i := range fileCount {
		wg.Go(func() {
			<-start
			remote := fmt.Sprintf("%s/%02d", dir, i)
			src := object.NewStaticObjectInfo(remote, time.Time{}, 0, true, nil, f)
			_, err := f.Put(ctx, bytes.NewReader(nil), src)
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for i := range fileCount {
		_, err := f.NewObject(ctx, fmt.Sprintf("%s/%02d", dir, i))
		require.NoError(t, err)
	}
}

// InternalTestDirectoryMarkerLifecycle checks removal and multipart marker creation.
func (f *Fs) InternalTestDirectoryMarkerLifecycle(t *testing.T) {
	if !f.opt.DirectoryMarkers {
		t.Skip("Directory markers are disabled")
	}
	ctx := context.Background()
	const dir = "marker-lifecycle"
	const remote = dir + "/file"
	defer func() { _ = f.Purge(ctx, dir) }()

	src := object.NewStaticObjectInfo(remote, time.Now(), 1, true, nil, f)
	_, writer, err := f.OpenChunkWriter(ctx, remote, src)
	require.NoError(t, err)
	committed := false
	defer func() {
		if !committed {
			_ = writer.Abort(ctx)
		}
	}()
	_, err = writer.WriteChunk(ctx, 0, strings.NewReader("x"))
	require.NoError(t, err)
	require.NoError(t, writer.Close(ctx))
	committed = true

	require.ErrorIs(t, f.Rmdir(ctx, dir), fs.ErrorDirectoryNotEmpty)
	o, err := f.NewObject(ctx, remote)
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
	entries, err := f.List(ctx, dir)
	require.NoError(t, err, "the marker keeps the directory after its last file is removed")
	require.Empty(t, entries)

	rooted, err := fs.NewFs(ctx, fspath.JoinRootPath(fs.ConfigStringFull(f), dir))
	require.NoError(t, err)
	require.NoError(t, rooted.Rmdir(ctx, ""))
	_, err = f.List(ctx, dir)
	require.ErrorIs(t, err, fs.ErrorDirNotFound)
	require.NoError(t, f.Rmdir(ctx, dir))

	src = object.NewStaticObjectInfo(dir+"/", time.Now(), 1, true, nil, f)
	payload, err := f.Put(ctx, strings.NewReader("x"), src)
	require.NoError(t, err)
	require.ErrorIs(t, f.Rmdir(ctx, dir), fs.ErrorDirectoryNotEmpty)
	require.NoError(t, payload.Remove(ctx))
}

// InternalTestImplicitDirectoryListing compares normal and recursive listing for older objects.
func (f *Fs) InternalTestImplicitDirectoryListing(t *testing.T) {
	if !f.opt.DirectoryMarkers {
		t.Skip("Directory markers are disabled")
	}
	ctx := context.Background()
	const dir = "implicit-directory"
	defer func() { _ = f.Purge(ctx, dir) }()
	bucketName, markerPath := f.split(dir + "/")
	req := objectstorage.PutObjectRequest{
		NamespaceName: new(f.opt.Namespace),
		BucketName:    new(bucketName),
		ObjectName:    new(markerPath + "nested/file"),
		ContentLength: new(int64(1)),
	}
	require.NoError(t, f.pacer.Call(func() (bool, error) {
		req.PutObjectBody = io.NopCloser(strings.NewReader("x"))
		resp, err := f.srv.PutObject(ctx, req)
		return shouldRetry(ctx, resp.HTTPResponse(), err)
	}))
	want := fstest.NewDirectory(ctx, t, f, dir+"/nested").ModTime(ctx)
	var seen []string
	require.NoError(t, f.ListR(ctx, dir, func(entries fs.DirEntries) error {
		for _, entry := range entries {
			if d, ok := entry.(fs.Directory); ok {
				seen = append(seen, d.Remote())
				assert.True(t, want.Equal(d.ModTime(ctx)))
			}
		}
		return nil
	}))
	assert.Equal(t, []string{dir + "/nested"}, seen)
}

// InternalTest runs backend-specific integration tests.
func (f *Fs) InternalTest(t *testing.T) {
	t.Run("GzipEncoding", f.InternalTestGzipEncoding)
	t.Run("PurgeBatches", f.InternalTestPurgeBatches)
	t.Run("PurgeDirectoryMarkers", f.InternalTestPurgeDirectoryMarkers)
	t.Run("DirectoryMarkersConcurrentCreation", f.InternalTestDirectoryMarkersConcurrentCreation)
	t.Run("DirectoryMarkerLifecycle", f.InternalTestDirectoryMarkerLifecycle)
	t.Run("ImplicitDirectoryListing", f.InternalTestImplicitDirectoryListing)
}

func (f *Fs) SetUploadChunkSize(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setUploadChunkSize(cs)
}

func (f *Fs) SetUploadCutoff(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setUploadCutoff(cs)
}

func (f *Fs) SetCopyCutoff(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setCopyCutoff(cs)
}

var (
	_ fstests.SetUploadChunkSizer = (*Fs)(nil)
	_ fstests.SetUploadCutoffer   = (*Fs)(nil)
	_ fstests.SetCopyCutoffer     = (*Fs)(nil)
)
