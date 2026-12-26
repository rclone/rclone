//go:build !windows && !darwin

package webdav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelFixture overrides only the streaming path. Small uploads use Put and
// cannot expose an error returned while x/net/webdav is still writing a pipe.
type cancelFixture struct {
	fs.Fs
	features fs.Features
}

func (f *cancelFixture) Features() *fs.Features { return &f.features }

func cancelDAV(t *testing.T, put func(context.Context, io.Reader) error) (*WebDAV, string) {
	t.Helper()
	root := t.TempDir()
	base, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	fixture := &cancelFixture{Fs: base, features: *base.Features()}
	fixture.features.PutStream = func(ctx context.Context, in io.Reader, _ fs.ObjectInfo, _ ...fs.OpenOption) (fs.Object, error) {
		return nil, put(ctx, in)
	}
	opt := Opt
	opt.HTTP.ListenAddr = []string{testBindAddress}
	w, err := newWebDAV(context.Background(), fixture, &opt, &vfscommon.Opt, &proxy.Opt)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, w.Shutdown()) })
	return w, root
}

func TestStreamingPutCancellation(t *testing.T) {
	t.Run("during_write", func(t *testing.T) { testCancelledRequest(t, false) })
	t.Run("after_body", func(t *testing.T) { testCancelledRequest(t, true) })
}

func testCancelledRequest(t *testing.T, drain bool) {
	waiting := make(chan struct{})
	result := make(chan error, 1)
	w, root := cancelDAV(t, func(ctx context.Context, in io.Reader) error {
		if drain {
			if _, err := io.Copy(io.Discard, in); err != nil {
				return err
			}
		}
		close(waiting)
		var err error
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(3 * time.Second):
			err = errors.New("backend still running after client cancellation")
		}
		result <- err
		return err
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Exceed the default read buffer so a stalled backend can block Write.
	size := 2 << 20
	if !drain {
		size = 20 << 20
	}
	req := httptest.NewRequest(http.MethodPut, "http://fixture/pending", strings.NewReader(strings.Repeat("x", size))).WithContext(ctx)
	out := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); w.ServeHTTP(out, req) }()
	select {
	case <-waiting:
		cancel()
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not reach the backend")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not finish")
	}
	require.ErrorIs(t, <-result, context.Canceled)
	require.GreaterOrEqual(t, out.Code, 400)
	_, err := os.Stat(root + "/pending")
	assert.ErrorIs(t, err, os.ErrNotExist)
}
