//go:build windows

package local

import (
	"fmt"
	"strings"

	"github.com/rclone/rclone/fs"
	"golang.org/x/sys/windows"
)

// AboutVolumeGroup identifies the actual mounted volume, not just its drive
// letter. If Windows cannot provide a volume GUID (e.g. for some network
// shares), the caller falls back to the exact remote path.
func (f *Fs) AboutVolumeGroup() (string, error) {
	root, err := windows.UTF16PtrFromString(f.root)
	if err != nil {
		return "", err
	}
	mount := make([]uint16, 32768)
	if err = windows.GetVolumePathName(root, &mount[0], uint32(len(mount))); err != nil {
		return "", fmt.Errorf("get volume path: %w", err)
	}
	volume := make([]uint16, 128)
	if err = windows.GetVolumeNameForVolumeMountPoint(&mount[0], &volume[0], uint32(len(volume))); err != nil {
		return "", fmt.Errorf("get volume name: %w", err)
	}
	return "local:" + strings.ToLower(windows.UTF16ToString(volume)), nil
}

var _ fs.AboutVolumeGrouper = (*Fs)(nil)
