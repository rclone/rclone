//go:build !plan9

package http

import (
	"errors"
	"runtime"
	"syscall"
)

// isConnRefused returns true if err is a connection refused error.
//
// Windows returns WSAECONNREFUSED which isn't syscall.ECONNREFUSED there.
func isConnRefused(err error) bool {
	const wsaeconnrefused = syscall.Errno(10061)
	return errors.Is(err, syscall.ECONNREFUSED) || (runtime.GOOS == "windows" && errors.Is(err, wsaeconnrefused))
}
