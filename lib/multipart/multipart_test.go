package multipart

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/atexit"
	"github.com/rclone/rclone/lib/pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeChunkWriter struct {
	writeChunk func(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error)
	close      func(ctx context.Context) error
	abort      func(ctx context.Context) error
}

func (w *fakeChunkWriter) WriteChunk(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error) {
	if w.writeChunk != nil {
		return w.writeChunk(ctx, chunkNumber, reader)
	}
	return 0, nil
}

func (w *fakeChunkWriter) Close(ctx context.Context) error {
	if w.close != nil {
		return w.close(ctx)
	}
	return nil
}

func (w *fakeChunkWriter) Abort(ctx context.Context) error {
	if w.abort != nil {
		return w.abort(ctx)
	}
	return nil
}

type fakeOpenChunkWriter struct {
	open func(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error)
}

func (f *fakeOpenChunkWriter) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
	return f.open(ctx, remote, src, options...)
}

func TestUploadMultipartAbortUsesUncanceledContext(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.UserAgent = "test-abort-ctx"
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	started := make(chan struct{})
	var once sync.Once
	var abortCalled bool
	var abortCtxErr error
	var hasDeadline bool
	var gotUA string

	writer := &fakeChunkWriter{
		writeChunk: func(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error) {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return 0, ctx.Err()
		},
		abort: func(ctx context.Context) error {
			abortCalled = true
			abortCtxErr = ctx.Err()
			_, hasDeadline = ctx.Deadline()
			gotUA = fs.GetConfig(ctx).UserAgent
			return nil
		},
	}

	open := &fakeOpenChunkWriter{
		open: func(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
			return fs.ChunkWriterInfo{
				ChunkSize:   16,
				Concurrency: 2,
			}, writer, nil
		},
	}

	go func() {
		<-started
		cancel()
	}()

	src := object.NewStaticObjectInfo("test", time.Now(), 32, true, nil, nil)
	in := bytes.NewReader(bytes.Repeat([]byte("a"), 32))

	_, err := UploadMultipart(ctx, src, in, UploadMultipartOptions{Open: open})
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.True(t, abortCalled)
	assert.NoError(t, abortCtxErr)
	assert.True(t, hasDeadline)
	assert.Equal(t, "test-abort-ctx", gotUA)
	assert.Equal(t, 0, pool.Global().InUse())
}

func TestUploadMultipartPreCancelledContextAbortsWithoutClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var closeCalled bool
	var abortCalled bool
	var abortCtxErr error

	writer := &fakeChunkWriter{
		close: func(ctx context.Context) error {
			closeCalled = true
			return nil
		},
		abort: func(ctx context.Context) error {
			abortCalled = true
			abortCtxErr = ctx.Err()
			return nil
		},
	}

	open := &fakeOpenChunkWriter{
		open: func(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
			cancel()
			return fs.ChunkWriterInfo{
				ChunkSize:   16,
				Concurrency: 2,
			}, writer, nil
		},
	}

	src := object.NewStaticObjectInfo("test", time.Now(), 32, true, nil, nil)
	in := bytes.NewReader(bytes.Repeat([]byte("a"), 32))

	_, err := UploadMultipart(ctx, src, in, UploadMultipartOptions{Open: open})
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.False(t, closeCalled)
	assert.True(t, abortCalled)
	assert.NoError(t, abortCtxErr)
	assert.Equal(t, 0, pool.Global().InUse())
}

type readErrorSource struct {
	chunk1Done chan struct{}
	readBytes  int
	err        error
}

func (r *readErrorSource) Read(p []byte) (n int, err error) {
	if r.readBytes < 16 {
		toRead := min(len(p), 16-r.readBytes)
		for i := 0; i < toRead; i++ {
			p[i] = 'x'
		}
		r.readBytes += toRead
		return toRead, nil
	}
	<-r.chunk1Done
	return 0, r.err
}

func TestUploadMultipartSourceReadErrorWaitsForInFlightBeforeAbort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errReadBoom := errors.New("read boom")
	chunk1Started := make(chan struct{})
	var chunk1Once sync.Once
	var inFlight atomic.Int32
	var abortCalled bool
	var abortCtxErr error
	var inFlightAtAbort int32 = -1

	writer := &fakeChunkWriter{
		writeChunk: func(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error) {
			inFlight.Add(1)
			defer inFlight.Add(-1)
			chunk1Once.Do(func() {
				close(chunk1Started)
			})
			<-ctx.Done()
			return 0, ctx.Err()
		},
		abort: func(ctx context.Context) error {
			abortCalled = true
			abortCtxErr = ctx.Err()
			inFlightAtAbort = inFlight.Load()
			return nil
		},
	}

	open := &fakeOpenChunkWriter{
		open: func(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
			return fs.ChunkWriterInfo{
				ChunkSize:   16,
				Concurrency: 2,
			}, writer, nil
		},
	}

	src := object.NewStaticObjectInfo("test", time.Now(), 32, true, nil, nil)
	r := &readErrorSource{
		chunk1Done: chunk1Started,
		err:        errReadBoom,
	}

	_, err := UploadMultipart(ctx, src, r, UploadMultipartOptions{Open: open})
	require.Error(t, err)
	assert.True(t, errors.Is(err, errReadBoom))
	assert.True(t, abortCalled)
	assert.NoError(t, abortCtxErr)
	assert.Equal(t, int32(0), inFlightAtAbort)
	assert.Equal(t, 0, pool.Global().InUse())
}

func inShutdownChild(t *testing.T) bool {
	if os.Getenv("RCLONE_TEST_SHUTDOWN_CHILD") == "1" {
		return true
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "RCLONE_TEST_SHUTDOWN_CHILD=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shutdown check failed (%v)\n%s", err, output)
	}
	return false
}

func TestUploadAbortDuringShutdown(t *testing.T) {
	if !inShutdownChild(t) {
		return
	}

	var aborted, finalized atomic.Bool
	writer := &fakeChunkWriter{
		writeChunk: func(ctx context.Context, n int, r io.ReadSeeker) (int64, error) {
			atexit.Run()
			return 16, nil
		},
		abort: func(context.Context) error {
			aborted.Store(true)
			return nil
		},
		close: func(context.Context) error {
			finalized.Store(true)
			return nil
		},
	}
	open := &fakeOpenChunkWriter{open: func(context.Context, string, fs.ObjectInfo, ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
		return fs.ChunkWriterInfo{ChunkSize: 16, Concurrency: 1}, writer, nil
	}}
	src := object.NewStaticObjectInfo("test", time.Now(), -1, true, nil, nil)
	in := bytes.NewReader(bytes.Repeat([]byte("x"), 32))
	_, err := UploadMultipart(context.Background(), src, in, UploadMultipartOptions{Open: open})
	require.Equal(t, 16, in.Len())
	require.True(t, aborted.Load())
	assert.False(t, finalized.Load(), "an aborted upload must not be finalized")
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUploadShutdownDuringClose(t *testing.T) {
	if !inShutdownChild(t) {
		return
	}

	var aborted atomic.Bool
	exitDone := make(chan struct{})

	writer := &fakeChunkWriter{
		writeChunk: func(ctx context.Context, n int, r io.ReadSeeker) (int64, error) {
			return 16, nil
		},
		abort: func(context.Context) error {
			aborted.Store(true)
			return nil
		},
		close: func(ctx context.Context) error {
			go func() {
				atexit.Run()
				close(exitDone)
			}()
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Error("close timed out waiting for context cancellation")
			}
			return nil
		},
	}
	open := &fakeOpenChunkWriter{open: func(context.Context, string, fs.ObjectInfo, ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
		return fs.ChunkWriterInfo{ChunkSize: 16, Concurrency: 1}, writer, nil
	}}
	src := object.NewStaticObjectInfo("test", time.Now(), 16, true, nil, nil)
	in := bytes.NewReader(bytes.Repeat([]byte("x"), 16))
	_, err := UploadMultipart(context.Background(), src, in, UploadMultipartOptions{Open: open})

	select {
	case <-exitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for exit callback")
	}

	require.NoError(t, err)
	assert.False(t, aborted.Load())
}
