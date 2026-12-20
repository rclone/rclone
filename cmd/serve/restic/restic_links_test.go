package restic

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResticPrivateReposLinks checks a user can't reach another user's
// private repository by uploading a symlink when the remote uses --links.
func TestResticPrivateReposLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs privileges on Windows")
	}
	ctx := context.Background()
	root := t.TempDir()
	bobKeys := filepath.Join(root, "bob", "keys")
	require.NoError(t, os.MkdirAll(bobKeys, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(bobKeys, "k"), []byte("BOB"), 0600))

	opt := newOpt()
	opt.PrivateRepos = true
	opt.Auth.BasicUser = "alice"
	opt.Auth.BasicPass = "password"
	s, err := newServer(ctx, cmd.NewFsSrc([]string{":local,links=true:" + root}), &opt)
	require.NoError(t, err)
	router := s.server.Router()
	do := func(method, urlpath, body string, code int) {
		t.Helper()
		req := newAuthenticatedRequest(t, method, urlpath, strings.NewReader(body), "alice", "password")
		checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(code)})
	}

	// Controls: alice can use their own repository but not bob's
	do("POST", "/alice/config", "ALICE", http.StatusOK)
	do("GET", "/bob/keys/k", "", http.StatusForbidden)

	do("POST", "/alice/x"+fs.LinkSuffix, "../bob", http.StatusBadRequest)
	do("POST", "/alice/%78%2erclonelink", "../bob", http.StatusBadRequest)
	_, err = os.Lstat(filepath.Join(root, "alice", "x"))
	assert.True(t, os.IsNotExist(err), "symlink was created")

	do("GET", "/alice/x/keys/k", "", http.StatusNotFound)
	do("DELETE", "/alice/x/keys/k", "", http.StatusNotFound)
	assert.FileExists(t, filepath.Join(bobKeys, "k"))
}
