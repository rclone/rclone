//go:build !windows && !darwin

package webdav

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRejectOverlappingPaths(t *testing.T) {
	for _, prefix := range []string{"", "/dav"} {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(root+"/a/b", 0700))
		require.NoError(t, os.WriteFile(root+"/a/b/item", []byte("keep"), 0600))
		f, err := fs.NewFs(t.Context(), root)
		require.NoError(t, err)
		opt := Opt
		opt.HTTP.ListenAddr = []string{testBindAddress}
		opt.HTTP.BaseURL = prefix
		vopt := vfscommon.Opt
		vopt.CaseInsensitive = true
		w, err := newWebDAV(t.Context(), f, &opt, &vopt, &proxy.Opt)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, w.Shutdown()) })
		for _, method := range []string{"COPY", "MOVE"} {
			for _, pair := range [][2]string{{"/a/b/item", "/a/b/item"}, {"/a", "/a"}, {"/a/b", "/a"}, {"/a", "/a/b/c"}, {"/a", "/A"}, {"/é", "/e\u0301"}, {"/a", "/"}, {"/", "/a"}} {
				req := httptest.NewRequest(method, "http://fixture"+pair[0], nil)
				req.Header.Set("Destination", "http://fixture"+prefix+pair[1])
				res := httptest.NewRecorder()
				w.ServeHTTP(res, req)
				require.Equal(t, http.StatusForbidden, res.Code, "%s %s %v", prefix, method, pair)
				data, err := os.ReadFile(root + "/a/b/item")
				require.NoError(t, err)
				require.Equal(t, "keep", string(data))
			}
		}
		req := httptest.NewRequest("COPY", "http://fixture/a/b/item", nil)
		req.Header.Set("Destination", "http://fixture"+prefix+"/a/b/item2")
		res := httptest.NewRecorder()
		w.ServeHTTP(res, req)
		require.Equal(t, http.StatusCreated, res.Code)
		data, err := os.ReadFile(root + "/a/b/item2")
		require.NoError(t, err)
		require.Equal(t, "keep", string(data))
	}
}
