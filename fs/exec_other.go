//go:build !unix

package fs

// execWritable returns true if the current user can write to path.
//
// It isn't implemented on this platform so always returns false.
func execWritable(path string) bool {
	return false
}
