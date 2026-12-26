package webdav

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

type countedListFs struct {
	fs.Fs
	calls atomic.Int64
}

func (f *countedListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	f.calls.Add(1)
	return f.Fs.List(ctx, dir)
}

func TestPropfindBoundedListingsAndFreshNextRequest(t *testing.T) {
	for _, directory := range []string{"", "parent/child"} {
		t.Run(directory, func(t *testing.T) { checkPropfindListings(t, directory) })
	}
}

func checkPropfindListings(t *testing.T, directory string) {
	root := t.TempDir()
	fixture := filepath.Join(root, directory)
	require.NoError(t, os.MkdirAll(fixture, 0700))
	for i := 0; i < 20; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(fixture, fmt.Sprintf("file-%02d.txt", i)), []byte("fixture"), 0600))
	}
	base, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	f := &countedListFs{Fs: base}
	opt := Opt
	opt.HTTP.ListenAddr = []string{"127.0.0.1:0"}
	vopt := vfscommon.Opt
	vopt.DirCacheTime = 0
	w, err := newWebDAV(context.Background(), f, &opt, &vopt, &proxy.Opt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Shutdown()) })
	query := func() string {
		f.calls.Store(0)
		req := httptest.NewRequest("PROPFIND", "http://fixture/"+directory, nil)
		req.Header.Set("Depth", "1")
		out := httptest.NewRecorder()
		w.ServeHTTP(out, req)
		require.Equal(t, 207, out.Code)
		require.LessOrEqual(t, f.calls.Load(), int64(4), "one directory response must not relist for every child")
		t.Logf("backend listings: %d", f.calls.Load())
		return out.Body.String()
	}
	body := query()
	require.Contains(t, body, "file-19.txt")
	require.NoError(t, os.Rename(filepath.Join(fixture, "file-19.txt"), filepath.Join(fixture, "changed.txt")))
	body = query()
	require.Contains(t, body, "changed.txt")
	require.NotContains(t, body, "file-19.txt")
}
