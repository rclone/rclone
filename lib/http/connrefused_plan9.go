//go:build plan9

package http

// isConnRefused returns true if err is a connection refused error.
//
// Plan 9 doesn't support unix sockets so this is never true.
func isConnRefused(err error) bool {
	return false
}
