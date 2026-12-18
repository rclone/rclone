package downloaders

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

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/rclone/rclone/lib/ranges"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

type testItem struct {
	mu   sync.Mutex
	t    *testing.T
	rs   ranges.Ranges
	size int64
}

// HasRange returns true if the current ranges entirely include range
func (item *testItem) HasRange(r ranges.Range) bool {
	item.mu.Lock()
	defer item.mu.Unlock()
	return item.rs.Present(r)
}

// FindMissing adjusts r returning a new ranges.Range which only
// contains the range which needs to be downloaded. This could be
// empty - check with IsEmpty. It also adjust this to make sure it is
// not larger than the file.
func (item *testItem) FindMissing(r ranges.Range) (outr ranges.Range) {
	item.mu.Lock()
	defer item.mu.Unlock()
	outr = item.rs.FindMissing(r)
	// Clip returned block to size of file
	outr.Clip(item.size)
	return outr
}

// WriteAtNoOverwrite writes b to the file, but will not overwrite
// already present ranges.
//
// This is used by the downloader to write bytes to the file.
//
// It returns n the total bytes processed and skipped the number of
// bytes which were processed but not actually written to the file.
func (item *testItem) WriteAtNoOverwrite(b []byte, off int64) (n int, skipped int, err error) {
	item.mu.Lock()
	defer item.mu.Unlock()
	item.rs.Insert(ranges.Range{Pos: off, Size: int64(len(b))})

	// Check contents is correct
	in := readers.NewPatternReader(item.size)
	checkBuf := make([]byte, len(b))
	_, err = in.Seek(off, io.SeekStart)
	require.NoError(item.t, err)
	n, _ = in.Read(checkBuf)
	require.Equal(item.t, len(b), n)
	assert.Equal(item.t, checkBuf, b)

	return n, 0, nil
}

func TestDownloaders(t *testing.T) {
	r := fstest.NewRun(t)

	var (
		ctx    = context.Background()
		remote = "potato.txt"
		size   = int64(50*1024*1024 - 1234)
	)

	// Write the test file
	in := io.NopCloser(readers.NewPatternReader(size))
	src, err := operations.RcatSize(ctx, r.Fremote, remote, in, size, time.Now(), nil)
	require.NoError(t, err)
	assert.Equal(t, size, src.Size())

	newTest := func() (*testItem, *Downloaders) {
		item := &testItem{
			t:    t,
			size: size,
		}
		opt := vfscommon.Opt
		dls := New(ctx, item, &opt, remote, src)
		return item, dls
	}
	cancel := func(dls *Downloaders) {
		assert.NoError(t, dls.Close(nil))
	}

	t.Run("Download", func(t *testing.T) {
		item, dls := newTest()
		defer cancel(dls)

		for _, r := range []ranges.Range{
			{Pos: 100, Size: 250},
			{Pos: 500, Size: 250},
			{Pos: 25000000, Size: 250},
		} {
			err := dls.Download(r)
			require.NoError(t, err)
			assert.True(t, item.HasRange(r))
		}
	})

	t.Run("EnsureDownloader", func(t *testing.T) {
		item, dls := newTest()
		defer cancel(dls)
		r := ranges.Range{Pos: 40 * 1024 * 1024, Size: 250}
		err := dls.EnsureDownloader(r)
		require.NoError(t, err)
		assert.Eventually(t, func() bool {
			return item.HasRange(r)
		}, 10*time.Second, 10*time.Millisecond)
	})

	// A waiter for a range beyond the item's size but within the source
	// object's size must still be dispatched. _ensureDownloader will not
	// start a downloader for it, so nothing else would ever wake it.
	t.Run("DownloadBeyondItemSize", func(t *testing.T) {
		item := &testItem{
			t:    t,
			size: 1024 * 1024,
		}
		opt := vfscommon.Opt
		dls := New(ctx, item, &opt, remote, src)
		defer cancel(dls)

		done := make(chan error, 1)
		go func() {
			done <- dls.Download(ranges.Range{Pos: 40 * 1024 * 1024, Size: 250})
		}()

		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("Download did not return: the waiter was never dispatched")
		}
	})

	// A successful write must not be turned into a failure by a stale
	// error left over from a previous problem (e.g. the cache running
	// out of space earlier). Regression test: this used to make Write
	// return dls.lastErr even when the write itself succeeded, which
	// then got wrapped again by download() and stored back as the new
	// lastErr - causing the wrapped error message to grow without bound
	// on every subsequent write.
	t.Run("WriteDoesNotFailOnStaleError", func(t *testing.T) {
		item, dls := newTest()
		defer cancel(dls)

		dls.mu.Lock()
		dls.errorCount = dls.opt.DownloaderMaxErrors + 1
		dls.lastErr = fmt.Errorf("vfs reader: failed to write to cache file: %w", errors.New("no space left on device"))
		// A waiter for a range that isn't downloaded yet, so kickWaiters
		// doesn't dispatch it immediately and reaches the errorCount check.
		dls.waiters = append(dls.waiters, waiter{
			r:       ranges.Range{Pos: 10 * 1024 * 1024, Size: 250},
			errChan: make(chan error, 1),
		})
		dls.mu.Unlock()

		dl := &downloader{
			dls:       dls,
			quit:      make(chan struct{}),
			kick:      make(chan struct{}, 1),
			offset:    0,
			maxOffset: 1024,
		}

		p := make([]byte, 16)
		_, err := io.ReadFull(readers.NewPatternReader(item.size), p)
		require.NoError(t, err)

		n, err := dl.Write(p)
		require.NoError(t, err, "a successful write must not fail due to unrelated stale state")
		assert.Equal(t, len(p), n)
	})

	t.Run("DownloaderIdleTime", func(t *testing.T) {
		item := &testItem{
			t:    t,
			size: size,
		}
		opt := vfscommon.Opt
		opt.DownloaderIdleTime = fs.Duration(50 * time.Millisecond)
		dls := New(ctx, item, &opt, remote, src)
		defer cancel(dls)

		r := ranges.Range{Pos: 40 * 1024 * 1024, Size: 250}
		require.NoError(t, dls.EnsureDownloader(r))
		assert.Eventually(t, func() bool {
			return item.HasRange(r)
		}, 10*time.Second, 10*time.Millisecond)

		dls.mu.Lock()
		dl := dls.dls[0]
		dls.mu.Unlock()
		assert.Eventually(t, func() bool {
			dl.mu.Lock()
			defer dl.mu.Unlock()
			return dl.stop
		}, 2*time.Second, 10*time.Millisecond, "an idle downloader should stop after --vfs-cache-downloader-idle-time")
	})

	t.Run("DownloaderMaxErrors", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			maxErrors int
			wantErr   bool
		}{
			{name: "Exceeded", maxErrors: 2, wantErr: true},
			{name: "NotExceeded", maxErrors: 10, wantErr: false},
		} {
			t.Run(test.name, func(t *testing.T) {
				item := &testItem{
					t:    t,
					size: size,
				}
				opt := vfscommon.Opt
				opt.DownloaderMaxErrors = test.maxErrors
				dls := New(ctx, item, &opt, remote, src)
				defer cancel(dls)

				boom := errors.New("boom")
				dls.mu.Lock()
				dls.errorCount = 3
				dls.lastErr = boom
				dls.waiters = append(dls.waiters, waiter{
					r:       ranges.Range{Pos: 10 * 1024 * 1024, Size: 250},
					errChan: make(chan error, 1),
				})
				dls.mu.Unlock()

				err := dls.kickWaiters()
				if test.wantErr {
					assert.ErrorIs(t, err, boom)
				} else {
					assert.NoError(t, err)
				}
			})
		}
	})
}

type unknownSizeTestObject struct {
	*mockobject.ContentMockObject
	openCount atomic.Int32
	failAfter int64 // if >= 0, fail reading after this many bytes
	failErr   error
}

func (o *unknownSizeTestObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	for _, opt := range options {
		switch opt.(type) {
		case *fs.RangeOption, *fs.SeekOption:
			return nil, fmt.Errorf("unexpected range/seek option on unknown-size object: %T", opt)
		}
	}
	o.openCount.Add(1)
	rc, err := o.ContentMockObject.Open(ctx, options...)
	if err != nil {
		return nil, err
	}
	if o.failErr != nil && o.failAfter >= 0 {
		return &failingReader{rc: rc, failAfter: o.failAfter, failErr: o.failErr}, nil
	}
	return rc, nil
}

type failingReader struct {
	rc        io.ReadCloser
	readBytes int64
	failAfter int64
	failErr   error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.readBytes >= r.failAfter {
		return 0, r.failErr
	}
	rem := r.failAfter - r.readBytes
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := r.rc.Read(p)
	r.readBytes += int64(n)
	return n, err
}

func (r *failingReader) Close() error {
	return r.rc.Close()
}

type unknownSizeTestItem struct {
	mu        sync.Mutex
	size      int64
	rs        ranges.Ranges
	buf       []byte
	completed bool
	resetCnt  int
}

func (item *unknownSizeTestItem) HasRange(r ranges.Range) bool {
	item.mu.Lock()
	defer item.mu.Unlock()
	return item.rs.Present(r)
}

func (item *unknownSizeTestItem) FindMissing(r ranges.Range) (outr ranges.Range) {
	item.mu.Lock()
	defer item.mu.Unlock()
	outr = item.rs.FindMissing(r)
	if item.size >= 0 {
		outr.Clip(item.size)
	}
	return outr
}

func (item *unknownSizeTestItem) WriteAtNoOverwrite(b []byte, off int64) (n int, skipped int, err error) {
	item.mu.Lock()
	defer item.mu.Unlock()
	end := int(off) + len(b)
	if end > len(item.buf) {
		grown := make([]byte, end)
		copy(grown, item.buf)
		item.buf = grown
	}
	copy(item.buf[off:end], b)
	item.rs.Insert(ranges.Range{Pos: off, Size: int64(len(b))})
	return len(b), 0, nil
}

func (item *unknownSizeTestItem) IsUnknownSize() bool {
	item.mu.Lock()
	defer item.mu.Unlock()
	return item.size < 0
}

func (item *unknownSizeTestItem) CompleteUnknownSize(size int64) error {
	item.mu.Lock()
	defer item.mu.Unlock()
	item.size = size
	if int64(len(item.buf)) > size {
		item.buf = item.buf[:size]
	}
	item.completed = true
	return nil
}

func (item *unknownSizeTestItem) ResetUnknownSize() error {
	item.mu.Lock()
	defer item.mu.Unlock()
	item.buf = nil
	item.rs = nil
	item.resetCnt++
	return nil
}

func TestDownloadersUnknownSize(t *testing.T) {
	ctx := context.Background()
	fMock, err := mockfs.NewFs(ctx, "test", "root", nil)
	require.NoError(t, err)
	f := fMock.(*mockfs.Fs)

	t.Run("FullDownload", func(t *testing.T) {
		data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
		base := mockobject.New("unknown.bin").WithContent(data, mockobject.SeekModeNone)
		base.SetUnknownSize(true)
		base.SetFs(f)
		src := &unknownSizeTestObject{ContentMockObject: base, failAfter: -1}
		require.Equal(t, int64(-1), src.Size())

		item := &unknownSizeTestItem{size: -1}
		opt := vfscommon.Opt
		dls := New(ctx, item, &opt, "unknown.bin", src)
		defer func() { assert.NoError(t, dls.Close(nil)) }()

		err := dls.Download(ranges.Range{Pos: 0, Size: 16})
		require.NoError(t, err)

		item.mu.Lock()
		assert.True(t, item.completed)
		assert.Equal(t, int64(len(data)), item.size)
		assert.Equal(t, data, item.buf)
		item.mu.Unlock()
		assert.Equal(t, int32(1), src.openCount.Load())
	})

	t.Run("EmptyFile", func(t *testing.T) {
		base := mockobject.New("empty.bin").WithContent(nil, mockobject.SeekModeNone)
		base.SetUnknownSize(true)
		base.SetFs(f)
		src := &unknownSizeTestObject{ContentMockObject: base, failAfter: -1}

		item := &unknownSizeTestItem{size: -1}
		opt := vfscommon.Opt
		dls := New(ctx, item, &opt, "empty.bin", src)
		defer func() { assert.NoError(t, dls.Close(nil)) }()

		err := dls.Download(ranges.Range{Pos: 0, Size: 16})
		require.NoError(t, err)

		item.mu.Lock()
		assert.True(t, item.completed)
		assert.Equal(t, int64(0), item.size)
		assert.Empty(t, item.buf)
		item.mu.Unlock()
		assert.Equal(t, int32(1), src.openCount.Load())
	})

	t.Run("DownloadErrorPropagates", func(t *testing.T) {
		data := bytes.Repeat([]byte("abcd"), 1024)
		boom := errors.New("stream broken")
		base := mockobject.New("broken.bin").WithContent(data, mockobject.SeekModeNone)
		base.SetUnknownSize(true)
		base.SetFs(f)
		src := &unknownSizeTestObject{
			ContentMockObject: base,
			failAfter:         100,
			failErr:           boom,
		}

		item := &unknownSizeTestItem{size: -1}
		opt := vfscommon.Opt
		opt.DownloaderMaxErrors = 2
		dls := New(ctx, item, &opt, "broken.bin", src)
		defer func() { assert.NoError(t, dls.Close(nil)) }()

		err := dls.Download(ranges.Range{Pos: 0, Size: 16})
		require.Error(t, err)
		assert.ErrorIs(t, err, boom)

		item.mu.Lock()
		assert.False(t, item.completed)
		assert.Equal(t, int64(-1), item.size)
		item.mu.Unlock()
	})

	t.Run("CancelMidDownload", func(t *testing.T) {
		started := make(chan struct{})
		src := &blockingUnknownSizeObject{
			ContentMockObject: func() *mockobject.ContentMockObject {
				o := mockobject.New("cancel.bin").WithContent([]byte("partial-data"), mockobject.SeekModeNone)
				o.SetUnknownSize(true)
				o.SetFs(f)
				return o
			}(),
			started: started,
		}

		item := &unknownSizeTestItem{size: -1}
		opt := vfscommon.Opt
		dls := New(ctx, item, &opt, "cancel.bin", src)

		done := make(chan error, 1)
		go func() {
			done <- dls.Download(ranges.Range{Pos: 0, Size: 16})
		}()

		<-started
		cancelErr := errors.New("download cancelled")
		assert.NoError(t, dls.Close(cancelErr))
		err := <-done
		assert.ErrorIs(t, err, cancelErr)

		item.mu.Lock()
		assert.False(t, item.completed, "abandoned download must not mark unknown-size item complete")
		assert.Equal(t, int64(-1), item.size)
		item.mu.Unlock()
	})
}

type blockingUnknownSizeObject struct {
	*mockobject.ContentMockObject
	started chan struct{}
	once    sync.Once
}

func (o *blockingUnknownSizeObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	return &blockingUnknownSizeReader{
		ctx:     ctx,
		data:    []byte("partial-data"),
		started: o.started,
		once:    &o.once,
	}, nil
}

type blockingUnknownSizeReader struct {
	ctx     context.Context
	data    []byte
	sent    bool
	started chan struct{}
	once    *sync.Once
}

func (r *blockingUnknownSizeReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.data)
		r.once.Do(func() { close(r.started) })
		return n, nil
	}
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *blockingUnknownSizeReader) Close() error { return nil }
