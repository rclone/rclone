//go:build unix

package local

import "golang.org/x/sys/unix"

// oNoFollow makes an open fail if the final path component is a symlink.
const oNoFollow = unix.O_NOFOLLOW
