//go:build !windows && !darwin

package webdav

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLinksPlantedSymlinkBlocked checks a client of a server using --links
// can't reach outside the directory served through a symlink it uploaded.
func TestLinksPlantedSymlinkBlocked(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("SECRET"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "dir"), 0700))

	f, err := fs.NewFs(context.Background(), ":local,links=true:"+t.TempDir())
	require.NoError(t, err)
	opt := Opt
	opt.HTTP.ListenAddr = []string{testBindAddress}
	opt.Template.Path = testTemplate
	opt.Auth.BasicUser = testUser
	opt.Auth.BasicPass = testPass
	w, err := newWebDAV(context.Background(), f, &opt, &vfscommon.Opt, &proxy.Opt)
	require.NoError(t, err)
	go func() {
		assert.NoError(t, w.Serve())
	}()
	defer func() {
		assert.NoError(t, w.Shutdown())
	}()
	testURL := w.server.URLs()[0]

	do := func(method, urlPath, body, destination string) (int, string) {
		req, err := http.NewRequest(method, testURL+urlPath, strings.NewReader(body))
		require.NoError(t, err)
		req.SetBasicAuth(testUser, testPass)
		if destination != "" {
			req.Header.Set("Destination", testURL+destination)
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		got, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode, string(got)
	}

	// The upload replaces the empty directory, which the VFS still has cached
	status, _ := do("MKCOL", "x", "", "")
	require.Equal(t, http.StatusCreated, status)
	status, _ = do("PUT", "x.rclonelink", outside, "")
	require.Equal(t, http.StatusCreated, status)

	status, body := do("GET", "x/secret.txt", "", "")
	assert.Equal(t, http.StatusNotFound, status)
	assert.NotContains(t, body, "SECRET")
	_, body = do("PROPFIND", "x", "", "")
	assert.NotContains(t, body, "secret.txt")
	_, _ = do("COPY", "x/secret.txt", "", "copied.txt")
	_, _ = do("MOVE", "x/dir", "", "moved")
	_, _ = do("MOVE", "x/secret.txt", "", "moved.txt")
	_, _ = do("DELETE", "x/secret.txt", "", "")
	for _, name := range []string{"copied.txt", "moved.txt"} {
		_, body = do("GET", name, "", "")
		assert.NotContains(t, body, "SECRET", name)
	}
	assert.FileExists(t, secret)
	assert.DirExists(t, filepath.Join(outside, "dir"))
}
