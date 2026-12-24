//go:build darwin || dragonfly || freebsd || linux

package local

import (
	"fmt"
	"os"
	"syscall"

	"github.com/rclone/rclone/fs"
)

// AboutVolumeGroup returns an identifier for the volume containing f.root.
func (f *Fs) AboutVolumeGroup() (string, error) {
	fi, err := os.Stat(f.root)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fs.ErrorDirNotFound
		}
		return "", fmt.Errorf("failed to read volume id: %w", err)
	}
	statT, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("failed to read volume id")
	}
	return fmt.Sprintf("local:%d", uint64(statT.Dev)), nil
}

var _ fs.AboutVolumeGrouper = (*Fs)(nil)
