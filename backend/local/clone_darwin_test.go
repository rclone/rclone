//go:build darwin && cgo

package local

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/require"
)

// TestCloneInRootThroughSymlinkBlocked checks the server-side copy can't
// write outside the root when a destination directory has been swapped for
// a symlink after it was checked.
func TestCloneInRootThroughSymlinkBlocked(t *testing.T) {
	ctx := context.Background()

	evil := t.TempDir()
	evilFile := filepath.Join(evil, "victim.txt")
	require.NoError(t, os.WriteFile(evilFile, []byte("ORIGINAL"), 0600))

	fRaw, err := NewFs(ctx, "local", t.TempDir(), configmap.Simple{"links": "true"})
	require.NoError(t, err)
	f := fRaw.(*Fs)

	src := filepath.Join(t.TempDir(), "source.txt")
	require.NoError(t, os.WriteFile(src, []byte("PAYLOAD"), 0600))

	// Control: a clone into a destination directory works as normal, both
	// when the file is new and when it replaces an existing one.
	gate := filepath.Join(f.root, "gate")
	require.NoError(t, os.Mkdir(gate, 0777))
	for range 2 {
		require.NoError(t, f.cloneInRoot(src, filepath.Join(gate, "control.txt")))
		got, err := os.ReadFile(filepath.Join(gate, "control.txt"))
		require.NoError(t, err)
		require.Equal(t, "PAYLOAD", string(got))
		entries, err := os.ReadDir(gate)
		require.NoError(t, err)
		require.Len(t, entries, 1, "a temporary file was left in the destination")
	}

	// The state left by swapping gate for a symlink after it was checked.
	require.NoError(t, os.RemoveAll(gate))
	require.NoError(t, os.Symlink(evil, gate))

	err = f.cloneInRoot(src, filepath.Join(gate, "victim.txt"))
	require.Error(t, err, "cloning through a swapped symlink should be refused")
	got, err := os.ReadFile(evilFile)
	require.NoError(t, err)
	require.Equal(t, "ORIGINAL", string(got), "a file outside the destination was overwritten")
	entries, err := os.ReadDir(evil)
	require.NoError(t, err)
	require.Len(t, entries, 1, "a file escaped the destination into %q", evil)
	entries, err = os.ReadDir(f.root)
	require.NoError(t, err)
	require.Len(t, entries, 1, "a temporary file was left in the destination")
}
