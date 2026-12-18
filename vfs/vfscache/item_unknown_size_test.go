package vfscache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/rclone/rclone/lib/ranges"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unknownSizeObject wraps a ContentMockObject that reports Size() == -1 and
// rejects any RangeOption or SeekOption to verify full sequential downloads.
type unknownSizeObject struct {
	*mockobject.ContentMockObject
	openCount atomic.Int32
	openErr   error
	failAfter int64 // if >= 0, return failErr after reading this many bytes
	failErr   error
	readDelay time.Duration
	chunkSize int // if > 0, cap each Read() to chunkSize bytes
}

func newUnknownSizeObject(t *testing.T, remote string, content []byte) *unknownSizeObject {
	t.Helper()
	fMock, err := mockfs.NewFs(context.Background(), "test", "root", nil)
	require.NoError(t, err)
	o := mockobject.New(remote).WithContent(content, mockobject.SeekModeNone)
	o.SetUnknownSize(true)
	o.SetFs(fMock)
	return &unknownSizeObject{
		ContentMockObject: o,
		failAfter:         -1,
	}
}

func (o *unknownSizeObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	for _, opt := range options {
		switch opt.(type) {
		case *fs.RangeOption, *fs.SeekOption:
			return nil, fmt.Errorf("unexpected range/seek option on unknown-size object: %T", opt)
		}
	}
	o.openCount.Add(1)
	if o.openErr != nil {
		return nil, o.openErr
	}
	rc, err := o.ContentMockObject.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	return &unknownSizeReader{
		rc:        rc,
		failAfter: o.failAfter,
		failErr:   o.failErr,
		readDelay: o.readDelay,
		chunkSize: o.chunkSize,
	}, nil
}

type unknownSizeReader struct {
	rc        io.ReadCloser
	readBytes int64
	failAfter int64
	failErr   error
	readDelay time.Duration
	chunkSize int
}

func (r *unknownSizeReader) Read(p []byte) (int, error) {
	if r.readDelay > 0 {
		time.Sleep(r.readDelay)
	}
	if r.failErr != nil && r.failAfter >= 0 && r.readBytes >= r.failAfter {
		return 0, r.failErr
	}
	if r.chunkSize > 0 && len(p) > r.chunkSize {
		p = p[:r.chunkSize]
	}
	if r.failErr != nil && r.failAfter >= 0 {
		rem := r.failAfter - r.readBytes
		if int64(len(p)) > rem {
			p = p[:rem]
		}
	}
	n, err := r.rc.Read(p)
	r.readBytes += int64(n)
	return n, err
}

func (r *unknownSizeReader) Close() error {
	return r.rc.Close()
}

func TestItemUnknownSizeReadAndReopen(t *testing.T) {
	_, c := newItemTestCache(t)

	// Multi-chunk content larger than asyncreader buffer chunks
	content := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz0123456789"), 4000) // 144,000 bytes
	obj := newUnknownSizeObject(t, "unknown_multi.bin", content)
	obj.chunkSize = 4096
	require.Equal(t, int64(-1), obj.Size())

	item, _ := c.get("unknown_multi.bin")
	require.NoError(t, item.Open(obj))

	// First ReadAt from non-zero offset downloads the whole file and returns requested slice
	buf := make([]byte, 100)
	n, err := item.ReadAt(buf, 50000)
	require.NoError(t, err)
	assert.Equal(t, 100, n)
	assert.Equal(t, content[50000:50100], buf)

	// Size and Rs are updated to real length
	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)
	assert.Equal(t, int64(len(content)), item.getDiskSize())
	assert.True(t, item.HasRange(ranges.Range{Pos: 0, Size: int64(len(content))}))
	assert.Equal(t, int32(1), obj.openCount.Load())

	// Partial read crossing EOF
	tailBuf := make([]byte, 50)
	n, err = item.ReadAt(tailBuf, int64(len(content))-20)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 20, n)
	assert.Equal(t, content[len(content)-20:], tailBuf[:n])

	// Read at or past EOF
	n, err = item.ReadAt(tailBuf, int64(len(content)))
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, n)

	// Cache quota accounting reflects the real downloaded bytes
	assert.Equal(t, int64(len(content)), c.updateUsed())

	// Close and reopen: should reuse cached content and real size without re-downloading
	require.NoError(t, item.Close(nil))
	require.NoError(t, item.Open(obj))

	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)

	headBuf := make([]byte, 64)
	n, err = item.ReadAt(headBuf, 0)
	require.NoError(t, err)
	assert.Equal(t, 64, n)
	assert.Equal(t, content[:64], headBuf)
	assert.Equal(t, int32(1), obj.openCount.Load(), "reopening cached unknown-size item must not re-download")

	require.NoError(t, item.Close(nil))

	// Cache purge should remove the closed item and free exact space
	removed, spaceFreed := item.RemoveNotInUse(0, false)
	assert.True(t, removed)
	assert.Equal(t, int64(len(content)), spaceFreed)
}

func TestItemUnknownSizeEmpty(t *testing.T) {
	_, c := newItemTestCache(t)

	obj := newUnknownSizeObject(t, "unknown_empty.bin", nil)
	require.Equal(t, int64(-1), obj.Size())

	item, _ := c.get("unknown_empty.bin")
	require.NoError(t, item.Open(obj))

	buf := make([]byte, 32)
	n, err := item.ReadAt(buf, 0)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, n)

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(0), size)
	assert.Equal(t, int64(0), c.updateUsed())
	assert.Equal(t, int32(1), obj.openCount.Load())

	// Close and reopen empty cached file: should still be cached at size 0 without re-downloading
	require.NoError(t, item.Close(nil))
	require.NoError(t, item.Open(obj))

	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(0), size)

	n, err = item.ReadAt(buf, 0)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, int32(1), obj.openCount.Load())

	require.NoError(t, item.Close(nil))
}

func TestItemUnknownSizeConcurrentReaders(t *testing.T) {
	_, c := newItemTestCache(t)

	content := bytes.Repeat([]byte("concurrent-unknown-size-data-"), 2000) // 58,000 bytes
	obj := newUnknownSizeObject(t, "unknown_concurrent.bin", content)
	obj.chunkSize = 4096
	obj.readDelay = 2 * time.Millisecond

	item, _ := c.get("unknown_concurrent.bin")
	require.NoError(t, item.Open(obj))
	defer func() { assert.NoError(t, item.Close(nil)) }()

	const readers = 8
	var wg sync.WaitGroup
	errs := make(chan error, readers)

	for i := range readers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx == readers-1 {
				// One reader reads past EOF
				buf := make([]byte, 32)
				n, err := item.ReadAt(buf, int64(len(content))+100)
				if err != io.EOF || n != 0 {
					errs <- fmt.Errorf("reader %d past EOF: got n=%d err=%v", idx, n, err)
				}
				return
			}
			off := int64(idx * 5000)
			buf := make([]byte, 1024)
			n, err := item.ReadAt(buf, off)
			if err != nil {
				errs <- fmt.Errorf("reader %d at %d: %w", idx, off, err)
				return
			}
			if n != len(buf) || !bytes.Equal(buf, content[off:off+int64(len(buf))]) {
				errs <- fmt.Errorf("reader %d at %d: data mismatch", idx, off)
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, int32(1), obj.openCount.Load(), "concurrent readers must share a single full download")
	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)
	assert.Equal(t, int64(len(content)), c.updateUsed())
}

func TestItemUnknownSizeDownloadError(t *testing.T) {
	_, c := newItemTestCache(t)
	c.opt.DownloaderMaxErrors = 2

	content := bytes.Repeat([]byte("error-test-data-"), 512)
	boom := errors.New("simulated network failure")
	obj := newUnknownSizeObject(t, "unknown_fail.bin", content)
	obj.chunkSize = 256
	obj.failAfter = 512
	obj.failErr = boom

	item, _ := c.get("unknown_fail.bin")
	require.NoError(t, item.Open(obj))

	buf := make([]byte, 64)
	n, err := item.ReadAt(buf, 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 0, n)

	// Item size must remain unknown (-1) after a failed download, never frozen at partial byte count
	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), size)

	require.NoError(t, item.Close(nil))

	// Now simulate the remote recovering: reopening must download cleanly from scratch
	obj.failErr = nil
	obj.failAfter = -1
	require.NoError(t, item.Open(obj))

	full := make([]byte, len(content))
	n, err = item.ReadAt(full, 0)
	require.NoError(t, err)
	assert.Equal(t, len(content), n)
	assert.Equal(t, content, full)

	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)
	assert.Equal(t, int64(len(content)), c.updateUsed())

	require.NoError(t, item.Close(nil))
}

func TestItemUnknownSizeResetAndReDownload(t *testing.T) {
	_, c := newItemTestCache(t)

	content := bytes.Repeat([]byte("reset-test-data-"), 1024)
	obj := newUnknownSizeObject(t, "unknown_reset.bin", content)

	item, _ := c.get("unknown_reset.bin")
	require.NoError(t, item.Open(obj))
	defer func() { assert.NoError(t, item.Close(nil)) }()

	buf := make([]byte, 64)
	n, err := item.ReadAt(buf, 0)
	require.NoError(t, err)
	assert.Equal(t, 64, n)
	assert.Equal(t, content[:64], buf)
	assert.Equal(t, int64(len(content)), c.updateUsed())

	// Reset (as triggered by ENOSPC cleaner) must free space and restore unknown-size state
	rr, spaceFreed, err := item.Reset()
	require.NoError(t, err)
	assert.Equal(t, ResetComplete, rr)
	assert.Equal(t, int64(len(content)), spaceFreed)
	assert.Equal(t, int64(0), c.updateUsed())

	// Subsequent read must re-download cleanly
	n, err = item.ReadAt(buf, 100)
	require.NoError(t, err)
	assert.Equal(t, 64, n)
	assert.Equal(t, content[100:164], buf)
	assert.Equal(t, int32(2), obj.openCount.Load())
	assert.Equal(t, int64(len(content)), c.updateUsed())
}

func TestItemUnknownSizeIncompleteReloadAndQuotaPurge(t *testing.T) {
	_, c := newItemTestCache(t)

	content := bytes.Repeat([]byte("quota-and-reload-"), 512) // 8704 bytes
	obj := newUnknownSizeObject(t, "unknown_reload.bin", content)

	// Simulate an incomplete download persisted before an unclean shutdown
	// (partial data on disk, Size == -1 in metadata).
	item, _ := c.get("unknown_reload.bin")
	require.NoError(t, item.Open(obj))
	n, _, err := item.WriteAtNoOverwrite(content[:100], 0)
	require.NoError(t, err)
	require.Equal(t, 100, n)
	require.NoError(t, item.Close(nil))

	// Reload from disk via newItem: must keep Size == -1 rather than adopting
	// the truncated 100-byte on-disk file size.
	reloaded := newItem(c, "unknown_reload.bin")
	size, err := reloaded.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), size)

	require.NoError(t, reloaded.Open(obj))
	full := make([]byte, len(content))
	n, err = reloaded.ReadAt(full, 0)
	require.NoError(t, err)
	assert.Equal(t, len(content), n)
	assert.Equal(t, content, full)

	size, err = reloaded.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)
	require.NoError(t, reloaded.Close(nil))

	// Put reloaded item into cache map and verify quota-driven purge accounts accurately
	c.put("unknown_reload.bin", reloaded)
	assert.Equal(t, int64(len(content)), c.updateUsed())

	c.opt.CacheMaxSize = fs.SizeSuffix(1)
	c.purgeOverQuota()
	assert.Equal(t, int64(0), c.updateUsed())
	assert.False(t, reloaded.Exists())
}

func TestItemUnknownSizeTruncateAndWriteAt(t *testing.T) {
	t.Run("TruncateZeroSkipsDownload", func(t *testing.T) {
		_, c := newItemTestCache(t)
		obj := newUnknownSizeObject(t, "trunc0.bin", []byte("should-not-be-downloaded"))

		item, _ := c.get("trunc0.bin")
		require.NoError(t, item.Open(obj))
		require.NoError(t, item.Truncate(0))

		size, err := item.GetSize()
		require.NoError(t, err)
		assert.Equal(t, int64(0), size)
		assert.True(t, item.IsDirty())
		assert.Equal(t, int32(0), obj.openCount.Load())

		// Clean up dirty state before close so it doesn't try to upload to mockfs
		item.mu.Lock()
		item.info.Dirty = false
		item.mu.Unlock()
		require.NoError(t, item.Close(nil))
	})

	t.Run("TruncateNonZeroPreservesPrefix", func(t *testing.T) {
		_, c := newItemTestCache(t)
		content := []byte("0123456789abcdef")
		obj := newUnknownSizeObject(t, "trunc5.bin", content)

		item, _ := c.get("trunc5.bin")
		require.NoError(t, item.Open(obj))
		require.NoError(t, item.Truncate(5))

		size, err := item.GetSize()
		require.NoError(t, err)
		assert.Equal(t, int64(5), size)

		buf := make([]byte, 16)
		n, err := item.ReadAt(buf, 0)
		assert.Equal(t, io.EOF, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, content[:5], buf[:n])

		item.mu.Lock()
		item.info.Dirty = false
		item.mu.Unlock()
		require.NoError(t, item.Close(nil))
	})

	t.Run("WriteAtPreservesRestOfFile", func(t *testing.T) {
		_, c := newItemTestCache(t)
		content := []byte("hello world!")
		obj := newUnknownSizeObject(t, "writeat.bin", content)

		item, _ := c.get("writeat.bin")
		require.NoError(t, item.Open(obj))

		n, err := item.WriteAt([]byte("WORLD"), 6)
		require.NoError(t, err)
		assert.Equal(t, 5, n)

		size, err := item.GetSize()
		require.NoError(t, err)
		assert.Equal(t, int64(len(content)), size)

		buf := make([]byte, len(content))
		n, err = item.ReadAt(buf, 0)
		require.NoError(t, err)
		assert.Equal(t, len(content), n)
		assert.Equal(t, []byte("hello WORLD!"), buf)

		item.mu.Lock()
		item.info.Dirty = false
		item.mu.Unlock()
		require.NoError(t, item.Close(nil))
	})
}
