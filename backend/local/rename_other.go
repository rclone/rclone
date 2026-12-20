//go:build !unix && !windows

package local

import (
	"os"
	"path/filepath"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/random"
)

// renameInRoot renames srcPath to dstRel within root.
//
// os.Root can't rename from outside itself, so a source outside f.root is
// first parked in f.root, which is trusted, then renamed into place within
// root and moved back if that fails.
//
// FIXME parking the source needs f.root to be writable and on the same
// volume as srcPath and isn't atomic.
func (f *Fs) renameInRoot(root *os.Root, srcPath, dstRel string) error {
	if srcRel, err := filepath.Rel(f.root, srcPath); err == nil && filepath.IsLocal(srcRel) {
		return root.Rename(srcRel, dstRel)
	}
	tmpRel := "." + random.String(16) + ".rclone-move"
	tmpPath := filepath.Join(f.root, tmpRel)
	if err := os.Rename(srcPath, tmpPath); err != nil {
		return err
	}
	if err := root.Rename(tmpRel, dstRel); err != nil {
		if undoErr := os.Rename(tmpPath, srcPath); undoErr != nil {
			fs.Errorf(nil, "Failed to move %q back to %q: %v", tmpPath, srcPath, undoErr)
		}
		return err
	}
	return nil
}
