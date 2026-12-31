// Accounting and limiting reader
// Unix specific functions.

//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package accounting

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/rclone/rclone/fs"
)

// startSignalHandler() sets a signal handler to catch SIGUSR2 and toggle throttling.
func (tb *tokenBucket) startSignalHandler() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR2)

	go func() {
		// This runs forever, but blocks until the signal is received.
		for {
			<-signals
			tb.toggleBandwidthLimit()
		}
	}()
}

func (tb *tokenBucket) toggleBandwidthLimit() {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	// if there's no bandwidth limit configured now, do nothing
	if !tb.currLimit.Bandwidth.IsSet() {
		fs.Debugf(nil, "SIGUSR2 received but no bandwidth limit configured right now, ignoring")
		return
	}

	tb.toggledOff = !tb.toggledOff
	prev := tb.curr
	// Detach current limiters before restoring the saved ones.
	// A core/bwlimit override can leave both sets active.
	tb._setBuckets(buckets{})
	tb._setBuckets(tb.prev)
	tb.prev = prev
	s, limit := "disabled", "off"
	if !tb.curr._isOff() {
		s = "enabled"
		limit = tb.currLimit.Bandwidth.String()
	}

	fs.Logf(nil, "Bandwidth limit %s by user (now %s)", s, limit)
}
