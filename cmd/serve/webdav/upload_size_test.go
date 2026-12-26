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

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sizeFixture overrides only the streaming path. Small uploads use Put and
// cannot expose an error returned while x/net/webdav is still writing a pipe.
type sizeFixture struct {
	fs.Fs
	features fs.Features
}

func (f *sizeFixture) Features() *fs.Features { return &f.features }

func sizeDAV(t *testing.T, put func(context.Context, io.Reader) error) (*WebDAV, string) {
	t.Helper()
	root := t.TempDir()
	base, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	fixture := &sizeFixture{Fs: base, features: *base.Features()}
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

func TestPutLengthFraming(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
		hint   string
		want   int
	}{
		{"conflicting", 3, "4", 400},
		{"standard", 3, "", 201},
		{"sequential", -1, "3", 201},
		{"unknown", -1, "", 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, root := sizeDAV(t, func(context.Context, io.Reader) error { return errors.New("unexpected stream") })
			body := strings.NewReader("abc")
			req := httptest.NewRequest(http.MethodPut, "http://fixture/item", body)
			req.Header.Set("Expect", "100-continue")
			req.ContentLength = tc.length
			if tc.length < 0 {
				req.TransferEncoding = []string{"chunked"}
			}
			if tc.hint != "" {
				req.Header.Set("X-Expected-Entity-Length", tc.hint)
			}
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			assert.Equal(t, tc.want, out.Code)
			if tc.want >= 400 {
				assert.Equal(t, 3, body.Len(), "an early rejection must not trigger 100 Continue")
				_, err := os.Stat(root + "/item")
				assert.ErrorIs(t, err, os.ErrNotExist)
			} else {
				data, err := os.ReadFile(root + "/item")
				require.NoError(t, err)
				assert.Equal(t, "abc", string(data))
			}
		})
	}
}

type fixtureSizeKey struct{ remote string }

func (f *sizeFixture) WithUploadSizeHint(ctx context.Context, remote string, n int64) context.Context {
	return context.WithValue(ctx, fixtureSizeKey{remote}, n)
}

func TestStreamingPutSizeHint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
		hint   string
		want   int64
	}{
		{"known", 2 << 20, "", 2 << 20},
		{"unknown", -1, "", -1},
		{"chunked", -1, "2097152", 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := make(chan int64, 1)
			w, _ := sizeDAV(t, func(ctx context.Context, in io.Reader) error {
				size, ok := ctx.Value(fixtureSizeKey{"sized.bin"}).(int64)
				if !ok {
					size = -1
				}
				observed <- size
				return errors.New("stop after observing the size")
			})
			req := httptest.NewRequest(http.MethodPut, "http://fixture/sized.bin", strings.NewReader(strings.Repeat("a", 2<<20)))
			req.ContentLength = tc.length
			if tc.length < 0 {
				req.TransferEncoding = []string{"chunked"}
			}
			if tc.hint != "" {
				req.Header.Set("X-Expected-Entity-Length", tc.hint)
			}
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			require.GreaterOrEqual(t, out.Code, 400)
			select {
			case size := <-observed:
				require.Equal(t, tc.want, size)
			default:
				t.Fatal("streaming backend was not reached")
			}
		})
	}
}

func TestInvalidUploadLength(t *testing.T) {
	w, _ := sizeDAV(t, func(context.Context, io.Reader) error { return errors.New("unexpected stream") })
	for _, vs := range [][]string{{""}, {"-1"}, {"+6"}, {"bad"}, {"9223372036854775808"}, {"6", "6"}} {
		body := strings.NewReader("prefix")
		r := httptest.NewRequest("PUT", "http://fixture/item", body)
		r.ContentLength = -1
		for _, v := range vs {
			r.Header.Add("X-Expected-Entity-Length", v)
		}
		out := httptest.NewRecorder()
		w.ServeHTTP(out, r)
		require.Equal(t, http.StatusBadRequest, out.Code)
		require.Equal(t, 6, body.Len())
	}
}

func TestLargeUploadSizeHint(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "http://fixture/large.bin", nil)
	req.ContentLength = -1
	req.Header.Set("X-Expected-Entity-Length", "6310512927")
	size, err := putExpectedLength(req)
	require.NoError(t, err)
	require.Equal(t, int64(6310512927), size)
}
