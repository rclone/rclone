//go:build !windows && !darwin

package webdav

import (
	"context"
	"errors"
	"io"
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

// rejectFixture overrides only the streaming path. Small uploads use Put and
// cannot expose an error returned while x/net/webdav is still writing a pipe.
type rejectFixture struct {
	fs.Fs
	features fs.Features
}

func (f *rejectFixture) Features() *fs.Features { return &f.features }

func rejectDAV(t *testing.T, put func(context.Context, io.Reader) error) (*WebDAV, string) {
	t.Helper()
	root := t.TempDir()
	base, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	fixture := &rejectFixture{Fs: base, features: *base.Features()}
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

func TestStreamingPutPreservesEarlyRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"quota", putHTTPError{507}, 507},
		{"duplicate", os.ErrExist, 409},
		{"opaque", errors.New("private error details"), 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, root := rejectDAV(t, func(context.Context, io.Reader) error { return tc.err })
			req := httptest.NewRequest("PUT", "http://fixture/rejected", strings.NewReader(strings.Repeat("x", 2<<20)))
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			assert.Equal(t, tc.want, out.Code)
			assert.NotContains(t, out.Body.String(), "private error details")
			_, err := os.Stat(root + "/rejected")
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
