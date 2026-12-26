//go:build unix

package fs

import "golang.org/x/sys/unix"

// execWritable returns true if the current user can write to path
func execWritable(path string) bool {
	return unix.Access(path, unix.W_OK) == nil
}
