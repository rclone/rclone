package accounting

import (
	"context"
	"fmt"
	"math"
	"testing"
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
		TokenBucket.curr, TokenBucket.currLimit = oldCurr, oldCurrLimit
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
	TokenBucket.curr = buckets{}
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
