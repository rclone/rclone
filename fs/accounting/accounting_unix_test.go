//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package accounting

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestToggleBandwidthLimitPreservesOverride(t *testing.T) {
	tb := new(tokenBucket)
	tb.mu.Lock()
	tb._setLimit(fs.BwTimeSlot{Bandwidth: fs.BwPair{Tx: fs.Mebi, Rx: fs.Mebi}}, "test")
	tb.mu.Unlock()

	out, err := tb.rcBwlimit(t.Context(), rc.Params{})
	require.NoError(t, err)
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecond"])
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecondTx"])
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecondRx"])

	tb.toggleBandwidthLimit()
	out, err = tb.rcBwlimit(t.Context(), rc.Params{})
	require.NoError(t, err)
	assert.Equal(t, int64(-1), out["bytesPerSecond"])
	assert.Equal(t, int64(-1), out["bytesPerSecondTx"])
	assert.Equal(t, int64(-1), out["bytesPerSecondRx"])

	out, err = tb.rcBwlimit(t.Context(), rc.Params{"rate": "2M"})
	require.NoError(t, err)
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecond"])
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecondTx"])
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecondRx"])

	tb.toggleBandwidthLimit()
	out, err = tb.rcBwlimit(t.Context(), rc.Params{})
	require.NoError(t, err)
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecond"])
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecondTx"])
	assert.Equal(t, int64(fs.Mebi), out["bytesPerSecondRx"])

	tb.mu.RLock()
	for i := range tb.curr {
		require.NotNil(t, tb.curr[i])
		require.NotNil(t, tb.prev[i])
		assert.NotSame(t, tb.curr[i], tb.prev[i])
		assert.Equal(t, rate.Limit(fs.Mebi), tb.curr[i].Limit())
		assert.Equal(t, rate.Limit(2*fs.Mebi), tb.prev[i].Limit())
	}
	tb.mu.RUnlock()

	tb.toggleBandwidthLimit()
	out, err = tb.rcBwlimit(t.Context(), rc.Params{})
	require.NoError(t, err)
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecond"])
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecondTx"])
	assert.Equal(t, int64(2*fs.Mebi), out["bytesPerSecondRx"])
}

func TestToggleBandwidthLimitWakesBlockedWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tb := new(tokenBucket)
		tb.mu.Lock()
		tb._setLimit(fs.BwTimeSlot{Bandwidth: fs.BwPair{Tx: 8 * fs.Kibi, Rx: 8 * fs.Kibi}}, "test")
		tb.mu.Unlock()

		done := make(chan struct{})
		start := time.Now()
		go func() {
			tb.LimitBandwidth(TokenBucketSlotTransportTx, 64*1024)
			close(done)
		}()
		synctest.Wait()

		select {
		case <-done:
			t.Fatal("LimitBandwidth returned before toggleBandwidthLimit")
		default:
		}

		tb.toggleBandwidthLimit()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Fatal("LimitBandwidth did not return after toggleBandwidthLimit")
		}

		assert.Less(t, time.Since(start), time.Second)

		tb.toggleBandwidthLimit()
		out, err := tb.rcBwlimit(t.Context(), rc.Params{})
		require.NoError(t, err)
		assert.Equal(t, int64(8*fs.Kibi), out["bytesPerSecond"])
		assert.Equal(t, int64(8*fs.Kibi), out["bytesPerSecondTx"])
		assert.Equal(t, int64(8*fs.Kibi), out["bytesPerSecondRx"])
	})
}
