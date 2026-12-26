package webdav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

type listingErrorFs struct {
	fs.Fs
	err   error
	calls int
}

func (f *listingErrorFs) List(context.Context, string) (fs.DirEntries, error) {
	f.calls++
	return nil, f.err
}

func TestReadMetadataErrorStatus(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		for _, tc := range []struct {
			name   string
			err    error
			status int
		}{
			{"permission", fs.ErrorPermissionDenied, 403},
			{"unavailable", errors.New("metadata temporarily unavailable"), 500},
			{"absent", fs.ErrorDirNotFound, 404},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				base, err := fs.NewFs(context.Background(), t.TempDir())
				require.NoError(t, err)
				f := &listingErrorFs{Fs: base, err: tc.err}
				opt := Opt
				opt.HTTP.ListenAddr = []string{"127.0.0.1:0"}
				w, err := newWebDAV(context.Background(), f, &opt, &vfscommon.Opt, &proxy.Opt)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, w.Shutdown()) })
				out := httptest.NewRecorder()
				w.ServeHTTP(out, httptest.NewRequest(method, "http://fixture/existing", nil))
				require.Positive(t, f.calls, "must actually exercise failed metadata lookup")
				require.Equal(t, tc.status, out.Code)
				if method == "GET" && tc.status != 404 {
					require.Equal(t, http.StatusText(tc.status), out.Body.String())
				}
			})
		}
	}
}
