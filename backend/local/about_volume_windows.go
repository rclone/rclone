//go:build windows

package local

import (
	"path/filepath"

	"github.com/rclone/rclone/fs"
)

// AboutVolumeGroup returns an identifier for the volume containing f.root.
func (f *Fs) AboutVolumeGroup() (string, error) {
	vol := filepath.VolumeName(f.root)
	if vol == "" {
		vol = f.root
	}
	return "local:" + vol, nil
}

var _ fs.AboutVolumeGrouper = (*Fs)(nil)
