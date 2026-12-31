package accounting

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestTokenBucketBurstScalesLargeBandwidthWithoutOverflow(t *testing.T) {
	bandwidth := 4 * fs.Tebi
	want := bandwidth / tokenBucketBurstScale
	if want > fs.SizeSuffix(math.MaxInt) {
		want = fs.SizeSuffix(math.MaxInt)
	}

	tb := newEmptyTokenBucket(bandwidth)
	require.NotNil(t, tb)
	assert.Equal(t, rate.Limit(bandwidth), tb.Limit())
	assert.Equal(t, int(want), tb.Burst())
}

func TestTokenBucketBurstCapsAtMaxInt(t *testing.T) {
	want := fs.SizeSuffix(fs.SizeSuffixMaxValue / tokenBucketBurstScale)
	if want > fs.SizeSuffix(math.MaxInt) {
		want = fs.SizeSuffix(math.MaxInt)
	}

	assert.Equal(t, int(want), tokenBucketBurst(fs.SizeSuffixMaxValue))
}

func TestRcBwLimit(t *testing.T) {
	call := rc.Calls.Get("core/bwlimit")
	assert.NotNil(t, call)

	// Set
	in := rc.Params{
		"rate": "1M",
	}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(1048576),
		"bytesPerSecondTx": int64(1048576),
		"bytesPerSecondRx": int64(1048576),
		"rate":             "1Mi",
	}, out)
	assert.Equal(t, rate.Limit(1048576), TokenBucket.curr[0].Limit())

	// Query
	in = rc.Params{}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(1048576),
		"bytesPerSecondTx": int64(1048576),
		"bytesPerSecondRx": int64(1048576),
		"rate":             "1Mi",
	}, out)

	// Set
	in = rc.Params{
		"rate": "10M:1M",
	}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(10485760),
		"bytesPerSecondTx": int64(10485760),
		"bytesPerSecondRx": int64(1048576),
		"rate":             "10Mi:1Mi",
	}, out)
	assert.Equal(t, rate.Limit(10485760), TokenBucket.curr[0].Limit())

	// Query
	in = rc.Params{}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(10485760),
		"bytesPerSecondTx": int64(10485760),
		"bytesPerSecondRx": int64(1048576),
		"rate":             "10Mi:1Mi",
	}, out)

	// Reset
	in = rc.Params{
		"rate": "off",
	}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(-1),
		"bytesPerSecondTx": int64(-1),
		"bytesPerSecondRx": int64(-1),
		"rate":             "off",
	}, out)
	assert.Nil(t, TokenBucket.curr[0])

	// Query
	in = rc.Params{}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, rc.Params{
		"bytesPerSecond":   int64(-1),
		"bytesPerSecondTx": int64(-1),
		"bytesPerSecondRx": int64(-1),
		"rate":             "off",
	}, out)

}

// Check options/set applies a changed --bwlimit to the token bucket
func TestBwLimitOptionsSet(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	TokenBucket.mu.Lock()
	oldBwLimit := ci.BwLimit
	oldStarted, oldTimetable, oldTicker := TokenBucket.started, TokenBucket.bwLimit, TokenBucket.tickerRunning
	oldCurr, oldCurrLimit := TokenBucket.curr, TokenBucket.currLimit
	TokenBucket.mu.Unlock()
	defer func() {
		TokenBucket.mu.Lock()
		defer TokenBucket.mu.Unlock()
		ci.BwLimit = oldBwLimit
		TokenBucket.started, TokenBucket.bwLimit, TokenBucket.tickerRunning = oldStarted, oldTimetable, oldTicker
		TokenBucket._setBuckets(oldCurr)
		TokenBucket.currLimit = oldCurrLimit
	}()

	setBwLimit := func(limit string) {
		t.Helper()
		_, err := rc.Calls.Get("options/set").Fn(ctx, rc.Params{"main": rc.Params{"BwLimit": limit}})
		require.NoError(t, err)
	}
	txLimit := func() rate.Limit {
		t.Helper()
		TokenBucket.mu.RLock()
		defer TokenBucket.mu.RUnlock()
		if TokenBucket.curr[TokenBucketSlotTransportTx] == nil {
			return 0
		}
		return TokenBucket.curr[TokenBucketSlotTransportTx].Limit()
	}

	// Nothing happens before the token bucket is started, as
	// StartTokenBucket reads the limit itself
	TokenBucket.mu.Lock()
	TokenBucket.started = false
	TokenBucket._setBuckets(buckets{})
	TokenBucket.mu.Unlock()
	setBwLimit("100k")
	assert.Equal(t, rate.Limit(0), txLimit())

	// Once started the limit is applied, changed and removed
	ci.BwLimit = nil
	TokenBucket.StartTokenBucket(ctx)
	setBwLimit("200k")
	assert.Equal(t, rate.Limit(200*1024), txLimit())
	setBwLimit("300k")
	assert.Equal(t, rate.Limit(300*1024), txLimit())
	setBwLimit("off")
	assert.Equal(t, rate.Limit(0), txLimit())

	// Setting another option leaves a limit from core/bwlimit alone
	_, err := rc.Calls.Get("core/bwlimit").Fn(ctx, rc.Params{"rate": "1M"})
	require.NoError(t, err)
	_, err = rc.Calls.Get("options/set").Fn(ctx, rc.Params{"main": rc.Params{"BwLimit": "off", "Transfers": ci.Transfers}})
	require.NoError(t, err)
	assert.Equal(t, rate.Limit(1024*1024), txLimit())

	// but changing --bwlimit replaces it, even with the limit in
	// force before core/bwlimit
	setBwLimit("")
	assert.Equal(t, rate.Limit(0), txLimit())

	// A timetable is applied for now and scheduled
	now := time.Now()
	setBwLimit(fmt.Sprintf("%s-00:00,400k %s-00:00,500k", now.Weekday().String()[:3], now.Add(24 * time.Hour).Weekday().String()[:3]))
	assert.Equal(t, rate.Limit(400*1024), txLimit())
	TokenBucket.mu.RLock()
	assert.True(t, TokenBucket.tickerRunning)
	TokenBucket.mu.RUnlock()
}

func TestTokenBucketEdgeBurst(t *testing.T) {
	assert.Equal(t, 1, tokenBucketEdgeBurst(1))
	assert.Equal(t, 1, tokenBucketEdgeBurst(64))
	assert.Equal(t, 1600, tokenBucketEdgeBurst(100*fs.Kibi))
	assert.Equal(t, 16384, tokenBucketEdgeBurst(1*fs.Mebi))
	assert.Equal(t, int((95*fs.Mebi)/tokenBucketBurstScale), tokenBucketEdgeBurst(95*fs.Mebi))
	assert.Equal(t, defaultMaxBurstSize, tokenBucketEdgeBurst(256*fs.Mebi))

	maxEdgeBurst := tokenBucketEdgeBurst(fs.SizeSuffixMaxValue)
	assert.Greater(t, maxEdgeBurst, 0)
	assert.LessOrEqual(t, maxEdgeBurst, math.MaxInt)

	tbs := newTokenBucket(fs.BwPair{Tx: 1 * fs.Mebi, Rx: 2 * fs.Mebi})
	require.NotNil(t, tbs[TokenBucketSlotTransportTx])
	require.NotNil(t, tbs[TokenBucketSlotTransportRx])
	require.NotNil(t, tbs[TokenBucketSlotAccounting])

	assert.Equal(t, 16384, tbs[TokenBucketSlotTransportTx].Burst())
	assert.Equal(t, 32768, tbs[TokenBucketSlotTransportRx].Burst())
	assert.Equal(t, defaultMaxBurstSize, tbs[TokenBucketSlotAccounting].Burst())
}

func TestLimitBandwidthLargeChunkExceedsBurst(t *testing.T) {
	tb := &tokenBucket{}
	tb.SetBwLimit(fs.BwPair{Tx: 100 * fs.Kibi, Rx: -1})
	require.NotNil(t, tb.curr[TokenBucketSlotTransportTx])
	assert.Equal(t, 1600, tb.curr[TokenBucketSlotTransportTx].Burst())

	start := time.Now()
	tb.LimitBandwidth(TokenBucketSlotTransportTx, 0)
	assert.Less(t, time.Since(start), 20*time.Millisecond)

	start = time.Now()
	tb.LimitBandwidth(TokenBucketSlotTransportTx, -10)
	assert.Less(t, time.Since(start), 20*time.Millisecond)

	start = time.Now()
	tb.LimitBandwidth(TokenBucketSlotTransportTx, 16*1024)
	duration := time.Since(start)
	assert.GreaterOrEqual(t, duration, 120*time.Millisecond)
	assert.Less(t, duration, 1*time.Second)
}

func TestLimitBandwidthDoesNotBlockSetBwLimit(t *testing.T) {
	tb := &tokenBucket{}
	tb.SetBwLimit(fs.BwPair{Tx: 8 * fs.Kibi, Rx: -1})
	require.NotNil(t, tb.curr[TokenBucketSlotTransportTx])
	assert.Equal(t, 128, tb.curr[TokenBucketSlotTransportTx].Burst())

	done := make(chan struct{})
	go func() {
		tb.LimitBandwidth(TokenBucketSlotTransportTx, 64*1024)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	tb.SetBwLimit(fs.BwPair{Tx: -1, Rx: -1})
	setBwLimitDuration := time.Since(start)
	assert.Less(t, setBwLimitDuration, 100*time.Millisecond)

	select {
	case <-done:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("LimitBandwidth did not exit within 250ms after SetBwLimit")
	}
}

func TestLimitBandwidthDisabledZeroAllocs(t *testing.T) {
	tb := &tokenBucket{}
	allocs := testing.AllocsPerRun(100, func() {
		tb.LimitBandwidth(TokenBucketSlotTransportTx, 4096)
	})
	assert.Equal(t, float64(0), allocs)
}

func TestWaitLimiterHandlesLargeNAndEdgeCases(t *testing.T) {
	waitLimiter(nil, 1000)

	limiter := newEmptyTokenBucketWithBurst(100*fs.Kibi, 1600)
	require.NotNil(t, limiter)

	start := time.Now()
	waitLimiter(limiter, 0)
	assert.Less(t, time.Since(start), 20*time.Millisecond)

	start = time.Now()
	waitLimiter(limiter, -10)
	assert.Less(t, time.Since(start), 20*time.Millisecond)

	zeroBurstLimiter := rate.NewLimiter(rate.Limit(100*fs.Kibi), 0)
	start = time.Now()
	waitLimiter(zeroBurstLimiter, 1000)
	assert.Less(t, time.Since(start), 20*time.Millisecond)

	start = time.Now()
	waitLimiter(limiter, 8*1024)
	duration := time.Since(start)
	assert.GreaterOrEqual(t, duration, 60*time.Millisecond)
	assert.Less(t, duration, 500*time.Millisecond)
}

func BenchmarkLimitBandwidthDisabled(b *testing.B) {
	tb := &tokenBucket{}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		tb.LimitBandwidth(TokenBucketSlotTransportTx, 4096)
	}
}

func TestDisableBandwidthDuringAccountingWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tb := &tokenBucket{}
		tb.SetBwLimit(fs.BwPair{Tx: 8 * fs.Kibi, Rx: 8 * fs.Kibi})
		done := make(chan struct{})
		go func() {
			tb.LimitBandwidth(TokenBucketSlotAccounting, 64*1024)
			close(done)
		}()
		synctest.Wait()
		time.Sleep(30 * time.Millisecond)
		tb.SetBwLimit(fs.BwPair{Tx: -1, Rx: -1})
		off := time.Now()
		<-done
		assert.Less(t, time.Since(off), 250*time.Millisecond, "accounting is still waiting on the previous limiter")
	})
}

func TestRaiseBandwidthDuringAccountingWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tb := &tokenBucket{}
		tb.SetBwLimit(fs.BwPair{Tx: 8 * fs.Kibi, Rx: 8 * fs.Kibi})
		done := make(chan struct{})
		go func() {
			tb.LimitBandwidth(TokenBucketSlotAccounting, 64*1024)
			close(done)
		}()
		synctest.Wait()
		time.Sleep(30 * time.Millisecond)
		tb.SetBwLimit(fs.BwPair{Tx: 10 * fs.Mebi, Rx: 10 * fs.Mebi})
		raised := time.Now()
		<-done
		assert.Less(t, time.Since(raised), 250*time.Millisecond, "accounting is still waiting on the previous limiter")
	})
}

func TestRepeatedBandwidthUpdatesPreserveProgress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rates    []string
		interval time.Duration
		updates  int
	}{
		{"unchanged", []string{"8k"}, time.Second, 10},
		{"alternating", []string{"9k", "8k"}, time.Second, 10},
		{"rapid_alternating", []string{"9k", "8k"}, 50 * time.Millisecond, 40},
		{"sustained_alternating", []string{"9k", "8k"}, 50 * time.Millisecond, 160},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tb := &tokenBucket{}
				set := func(rate string) {
					_, err := tb.rcBwlimit(context.Background(), rc.Params{"rate": rate})
					require.NoError(t, err)
				}
				set("8k")
				start := time.Now()
				done := make(chan time.Duration, 1)
				go func() {
					tb.LimitBandwidth(TokenBucketSlotAccounting, 64*1024)
					done <- time.Since(start)
				}()
				synctest.Wait()
				for i := range tc.updates {
					time.Sleep(tc.interval)
					set(tc.rates[i%len(tc.rates)])
					synctest.Wait()
				}
				elapsed := <-done
				t.Logf("64 KiB at 8–9 KiB/s took %s", elapsed)
				// Even at 9 KiB/s throughout, an initially empty bucket needs
				// more than 7 seconds to admit 64 KiB.
				assert.GreaterOrEqual(t, elapsed, 7*time.Second)
				assert.LessOrEqual(t, elapsed, 9*time.Second)
			})
		})
	}
}

func TestTokenBucketWaitStep(t *testing.T) {
	// 8 KiB/s with core 4 MiB burst
	tb8k := rate.NewLimiter(rate.Limit(8*fs.Kibi), defaultMaxBurstSize)
	assert.Equal(t, 128, tokenBucketWaitStep(tb8k))

	// 95 MiB/s with core 4 MiB burst
	tb95m := rate.NewLimiter(rate.Limit(95*fs.Mebi), defaultMaxBurstSize)
	assert.Equal(t, int((95*fs.Mebi)/tokenBucketBurstScale), tokenBucketWaitStep(tb95m))

	// 256 MiB/s
	tb256m := rate.NewLimiter(rate.Limit(256*fs.Mebi), defaultMaxBurstSize)
	assert.Equal(t, defaultMaxBurstSize, tokenBucketWaitStep(tb256m))

	// 4 TiB/s: verify no overflow and returns t.Burst()
	tb4t := rate.NewLimiter(rate.Limit(4*fs.Tebi), tokenBucketBurst(4*fs.Tebi))
	assert.Equal(t, tb4t.Burst(), tokenBucketWaitStep(tb4t))

	// 10 B/s
	tb10 := rate.NewLimiter(rate.Limit(10), defaultMaxBurstSize)
	assert.Equal(t, 1, tokenBucketWaitStep(tb10))

	// rate.Inf
	tbInf := rate.NewLimiter(rate.Inf, defaultMaxBurstSize)
	assert.Equal(t, tbInf.Burst(), tokenBucketWaitStep(tbInf))

	// burst == 0
	tbZeroBurst := rate.NewLimiter(rate.Limit(100*fs.Kibi), 0)
	assert.Equal(t, 0, tokenBucketWaitStep(tbZeroBurst))
}

func TestBandwidthChangesWithQueuedWaiters(t *testing.T) {
	for _, tc := range []struct {
		name string
		slot TokenBucketSlot
	}{
		{"accounting", TokenBucketSlotAccounting},
		{"transport_tx", TokenBucketSlotTransportTx},
	} {
		t.Run("raise_"+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tb := &tokenBucket{}
				tb.SetBwLimit(fs.BwPair{Tx: 8 * fs.Kibi, Rx: 8 * fs.Kibi})
				var wg sync.WaitGroup
				for range 32 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						tb.LimitBandwidth(tc.slot, 1024)
					}()
				}
				synctest.Wait()
				time.Sleep(time.Millisecond)
				tb.SetBwLimit(fs.BwPair{Tx: 10 * fs.Mebi, Rx: 10 * fs.Mebi})
				raised := time.Now()
				wg.Wait()
				assert.Less(t, time.Since(raised), 250*time.Millisecond)
			})
		})

		t.Run("lower_"+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tb := &tokenBucket{}
				tb.SetBwLimit(fs.BwPair{Tx: 512 * fs.Kibi, Rx: 512 * fs.Kibi})
				var completed atomic.Int32
				var wg sync.WaitGroup
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						tb.LimitBandwidth(tc.slot, 8192)
						completed.Add(1)
					}()
				}
				synctest.Wait()
				time.Sleep(time.Millisecond)
				tb.SetBwLimit(fs.BwPair{Tx: 8 * fs.Kibi, Rx: 8 * fs.Kibi})
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				assert.LessOrEqual(t, completed.Load(), int32(1))
				tb.SetBwLimit(fs.BwPair{Tx: -1, Rx: -1})
				wg.Wait()
			})
		})
	}
}

func BenchmarkLimitBandwidthEnabledHighRateParallel(b *testing.B) {
	tb := &tokenBucket{}
	tb.SetBwLimit(fs.BwPair{Tx: 10 * fs.Gibi, Rx: 10 * fs.Gibi})
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tb.LimitBandwidth(TokenBucketSlotTransportTx, 32*1024)
		}
	})
}
