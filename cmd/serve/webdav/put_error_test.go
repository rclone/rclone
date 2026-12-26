//go:build !windows && !darwin

package webdav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// x/net/webdav returns 405 for every destination Close error. A backend
// duplicate is a resource conflict and must remain distinguishable from an
// unrelated upload failure so Finder can present the collision to the user.
func TestPutMapsBackendExistsToConflict(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"duplicate", os.ErrExist, http.StatusConflict},
		{"invalid success status", putHTTPError{http.StatusOK}, http.StatusMethodNotAllowed},
		{"cloud forbidden", putHTTPError{http.StatusForbidden}, http.StatusForbidden},
		{"cloud rate limited", putHTTPError{http.StatusTooManyRequests}, http.StatusTooManyRequests},
		{"cloud unavailable", putHTTPError{http.StatusServiceUnavailable}, http.StatusServiceUnavailable},
		{"local capacity", putHTTPError{http.StatusInsufficientStorage}, http.StatusInsufficientStorage},
		{"wrapped status", fmt.Errorf("retained: %w", putHTTPError{http.StatusBadGateway}), http.StatusBadGateway},
		{"other", errors.New("injected upload rejection"), http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			f, err := fs.NewFs(context.Background(), root)
			require.NoError(t, err)
			wrapped := &putErrorFs{Fs: f, err: tc.err}
			opt := Opt
			opt.HTTP.ListenAddr = []string{testBindAddress}
			w, err := newWebDAV(context.Background(), wrapped, &opt, &vfscommon.Opt, &proxy.Opt)
			require.NoError(t, err)
			defer func() { assert.NoError(t, w.Shutdown()) }()

			req := httptest.NewRequest("PUT", "http://fixture/collision", strings.NewReader("new"))
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			require.Equal(t, tc.want, out.Code)
			require.Equal(t, int32(1), wrapped.calls.Load())
			_, err = os.Stat(root + "/collision")
			require.True(t, os.IsNotExist(err))
		})
	}
}

type putHTTPError struct{ status int }

func (e putHTTPError) Error() string   { return http.StatusText(e.status) }
func (e putHTTPError) HTTPStatus() int { return e.status }

type putErrorFs struct {
	fs.Fs
	err   error
	calls atomic.Int32
}

func (f *putErrorFs) Put(context.Context, io.Reader, fs.ObjectInfo, ...fs.OpenOption) (fs.Object, error) {
	f.calls.Add(1)
	return nil, f.err
}
