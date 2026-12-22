//go:build !unix

package local

// oNoFollow is not available on this OS so openFile relies on its Lstat
// check alone.
const oNoFollow = 0
