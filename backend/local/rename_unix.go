//go:build unix

package local

import (
	"os"
	"path/filepath"

	"github.com/rclone/rclone/fs"
	"golang.org/x/sys/unix"
)

// renameInRoot renames srcPath to dstRel within root.
//
// The parent of dstRel is opened through root and the rename made relative
// to that descriptor, so it lands inside root whatever happens to the path
// afterwards. srcPath may lie outside root.
func (f *Fs) renameInRoot(root *os.Root, srcPath, dstRel string) (err error) {
	dir, err := root.Open(filepath.Dir(dstRel))
	if err != nil {
		return err
	}
	defer fs.CheckClose(dir, &err)
	newName := filepath.Base(dstRel)
	if err = unix.Renameat(unix.AT_FDCWD, srcPath, int(dir.Fd()), newName); err != nil {
		return &os.LinkError{Op: "renameat", Old: srcPath, New: filepath.Join(f.root, dstRel), Err: err}
	}
	return nil
}
