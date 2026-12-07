//go:build !plan9 && !js && !aix

package ncdu

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v3"
	"github.com/gdamore/tcell/v3/vt"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/cmd/ncdu/scan"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/operations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, name, contents string) {
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o777))
	require.NoError(t, os.WriteFile(name, []byte(contents), 0o666))
}

func readFile(t *testing.T, name string) string {
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return string(data)
}

func TestDownloadEntry(t *testing.T) {
	ctx := context.Background()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(srcDir, "dir", "sub", "file1.txt"), "one")
	writeFile(t, filepath.Join(srcDir, "dir", "sub", "file2.txt"), "two")
	writeFile(t, filepath.Join(srcDir, "dir", "file3.txt"), "three")
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "dir", "sub", "empty"), 0o777))

	f, err := cache.Get(ctx, srcDir)
	require.NoError(t, err)
	fdst, err := cache.Get(ctx, dstDir)
	require.NoError(t, err)

	find := func(dir, remote string) fs.DirEntry {
		entries, err := f.List(ctx, dir)
		require.NoError(t, err)
		for _, entry := range entries {
			if entry.Remote() == remote {
				return entry
			}
		}
		t.Fatalf("%q not found", remote)
		return nil
	}

	t.Run("File", func(t *testing.T) {
		require.NoError(t, downloadEntry(ctx, f, fdst, find("dir/sub", "dir/sub/file1.txt")))
		assert.Equal(t, "one", readFile(t, filepath.Join(dstDir, "file1.txt")))
	})

	t.Run("Directory", func(t *testing.T) {
		require.NoError(t, downloadEntry(ctx, f, fdst, find("dir", "dir/sub")))
		assert.Equal(t, "one", readFile(t, filepath.Join(dstDir, "sub", "file1.txt")))
		assert.Equal(t, "two", readFile(t, filepath.Join(dstDir, "sub", "file2.txt")))
		assert.DirExists(t, filepath.Join(dstDir, "sub", "empty"))
		assert.NoFileExists(t, filepath.Join(dstDir, "sub", "file3.txt"))
	})
}

// newTestUI returns a UI showing the root of f on a mock screen
func newTestUI(t *testing.T, f fs.Fs) *UI {
	u := NewUI(f)
	var err error
	u.s, err = tcell.NewTerminfoScreenFromTty(vt.NewMockTerm(vt.MockOptSize{X: 80, Y: 24}))
	require.NoError(t, err)
	require.NoError(t, u.s.Init())
	t.Cleanup(u.s.Fini)

	rootChan, errChan, _ := scan.Scan(context.Background(), f)
	root := <-rootChan
	require.NoError(t, <-errChan)
	u.setCurrentDir(root)
	return u
}

// moveTo puts the cursor on the entry with the given remote
func moveTo(t *testing.T, u *UI, remote string) {
	for i, j := range u.sortPerm {
		if u.entries[j].Remote() == remote {
			u.dirPosMap[u.path] = dirPos{entry: i}
			return
		}
	}
	t.Fatalf("%q not found", remote)
}

func TestDownload(t *testing.T) {
	ctx := context.Background()
	f, err := cache.Get(ctx, ":memory:ncdu-download")
	require.NoError(t, err)
	for remote, contents := range map[string]string{
		"a.txt":         "a",
		"dir/c.txt":     "c",
		"dir/sub/b.txt": "b",
	} {
		_, err := operations.Rcat(ctx, f, remote, io.NopCloser(strings.NewReader(contents)), time.Now(), nil)
		require.NoError(t, err)
	}
	u := newTestUI(t, f)

	t.Run("Abort", func(t *testing.T) {
		dst := t.TempDir()
		t.Chdir(dst)
		moveTo(t, u, "a.txt")
		u.download()
		assert.Equal(t, "Download this item?", u.boxText[0])
		u.boxMenuButton = 0
		u.handleBoxOption()
		assert.Equal(t, []string{"Finished:", "Aborted!"}, u.boxText)
		assert.NoFileExists(t, filepath.Join(dst, "a.txt"))
	})

	t.Run("Selected", func(t *testing.T) {
		dst := t.TempDir()
		t.Chdir(dst)
		for _, remote := range []string{"a.txt", "dir"} {
			moveTo(t, u, remote)
			u.toggleSelectForCursor()
		}
		u.download()
		assert.Equal(t, "Download selected items?", u.boxText[0])
		u.boxMenuButton = 1
		u.handleBoxOption()
		assert.Equal(t, "Finished:", u.boxText[0], u.boxText)
		assert.Equal(t, "a", readFile(t, filepath.Join(dst, "a.txt")))
		assert.Equal(t, "c", readFile(t, filepath.Join(dst, "dir", "c.txt")))
		assert.Equal(t, "b", readFile(t, filepath.Join(dst, "dir", "sub", "b.txt")))
		assert.Empty(t, u.selectedEntries)
	})

	t.Run("NestedDirectory", func(t *testing.T) {
		dst := t.TempDir()
		t.Chdir(dst)
		moveTo(t, u, "dir")
		u.enter()
		moveTo(t, u, "dir/sub")
		u.download()
		u.boxMenuButton = 1
		u.handleBoxOption()
		assert.Equal(t, "Finished:", u.boxText[0], u.boxText)
		assert.Equal(t, "b", readFile(t, filepath.Join(dst, "sub", "b.txt")))
		assert.NoFileExists(t, filepath.Join(dst, "sub", "c.txt"))
	})
}
