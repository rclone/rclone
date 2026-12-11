package log

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetLogRing clears the process-global ring so each test starts from a
// known state. The output handler installed by core/log stays registered
// (AddOutput has no remove) and keeps writing to the ring.
//
// These tests must not call t.Parallel: they share logRing with every
// other test in this package that logs.
func resetLogRing() {
	startLogRing()
	logRing.mu.Lock()
	defer logRing.mu.Unlock()
	clear(logRing.lines)
	logRing.next = 1
}

func TestRcLog(t *testing.T) {
	resetLogRing()
	call := rc.Calls.Get("core/log")
	require.NotNil(t, call)
	out, err := call.Fn(context.Background(), rc.Params{})
	require.NoError(t, err)
	since := out["next"].(int64)
	fs.Errorf(nil, "hello from the ring")
	out, err = call.Fn(context.Background(), rc.Params{"since": since})
	require.NoError(t, err)
	lines := out["lines"].([]logLine)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0].Text, "hello from the ring")
	assert.Equal(t, "ERROR", lines[0].Level)
	assert.Equal(t, since+1, lines[0].Seq)
	assert.Equal(t, false, out["dropped"])

	// overflow the ring and check dropped is reported
	for range logRingSize + 10 {
		fs.Errorf(nil, "filler")
	}
	out, err = call.Fn(context.Background(), rc.Params{"since": since})
	require.NoError(t, err)
	assert.Equal(t, true, out["dropped"])
	assert.Len(t, out["lines"].([]logLine), logRingSize)
}

func TestRcLogSinceAhead(t *testing.T) {
	resetLogRing()
	call := rc.Calls.Get("core/log")
	require.NotNil(t, call)
	out, err := call.Fn(context.Background(), rc.Params{})
	require.NoError(t, err)
	since := out["next"].(int64)

	tests := map[string]int64{
		"next plus one":  since + 1,
		"next plus many": since + 100,
		"maximum int64":  int64(1<<63 - 1),
	}
	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			var got rc.Params
			var callErr error
			require.NotPanics(t, func() {
				got, callErr = call.Fn(context.Background(), rc.Params{"since": value})
			})
			require.NoError(t, callErr)
			assert.Empty(t, got["lines"])
			assert.Equal(t, since, got["next"])
			assert.Equal(t, false, got["dropped"])
		})
	}
}

func TestRcLogSinceNegative(t *testing.T) {
	resetLogRing()
	call := rc.Calls.Get("core/log")
	require.NotNil(t, call)

	// Lines at or below seq 0 never existed, so a negative since must
	// return the same window and dropped flag as since=0 while the ring
	// has not wrapped.
	for _, since := range []int64{-1, math.MinInt64} {
		want, err := call.Fn(context.Background(), rc.Params{"since": int64(0)})
		require.NoError(t, err)
		got, err := call.Fn(context.Background(), rc.Params{"since": since})
		require.NoError(t, err)
		assert.Equal(t, want, got, "since=%d", since)
		assert.Equal(t, false, got["dropped"], "since=%d", since)
	}

	// Once the ring has wrapped, a negative since is behind the oldest
	// retained line, so dropped must be reported.
	for range logRingSize + 10 {
		fs.Errorf(nil, "filler")
	}
	out, err := call.Fn(context.Background(), rc.Params{"since": int64(-1)})
	require.NoError(t, err)
	assert.Equal(t, true, out["dropped"])
	assert.Len(t, out["lines"].([]logLine), logRingSize)
}

// TestRcLogConcurrentStart races first core/log calls against concurrent
// log emission. The ring callback runs under Handler.mu (Handle holds it
// while invoking extra outputs), so startLogRing must never take
// Handler.mu (via AddOutput) while holding logRing.mu; a timeout turns a
// lock-order deadlock into a test failure instead of a hung run.
func TestRcLogConcurrentStart(t *testing.T) {
	resetLogRing()
	call := rc.Calls.Get("core/log")
	require.NotNil(t, call)

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					_, _ = call.Fn(context.Background(), rc.Params{})
					fs.Errorf(nil, "concurrent line")
				}
			}()
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("concurrent core/log calls deadlocked")
	}
}
