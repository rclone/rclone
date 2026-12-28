package accounting

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func TestLimitTPS(t *testing.T) {
	timeTransactions := func(n int, minTime, maxTime time.Duration) {
		start := time.Now()
		for range n {
			LimitTPS(context.Background())
		}
		dt := time.Since(start)
		assert.True(t, dt >= minTime && dt <= maxTime, "Expecting time between %v and %v, got %v", minTime, maxTime, dt)
	}

	t.Run("Off", func(t *testing.T) {
		assert.Nil(t, tpsLimit.bucket.Load())
		timeTransactions(100, 0*time.Millisecond, 100*time.Millisecond)
	})

	t.Run("On", func(t *testing.T) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.TPSLimit = 100.0
		ci.TPSLimitBurst = 0
		StartLimitTPS(ctx)
		assert.NotNil(t, tpsLimit.bucket.Load())
		defer func() {
			tpsLimit.mu.Lock()
			tpsLimit.started = false
			tpsLimit.bucket.Store(nil)
			tpsLimit.mu.Unlock()
		}()

		timeTransactions(100, 900*time.Millisecond, 5000*time.Millisecond)
	})
}

// Check options/set applies a changed --tpslimit or --tpslimit-burst
func TestLimitTPSOptionsSet(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	tpsLimit.mu.Lock()
	oldLimit, oldBurst := ci.TPSLimit, ci.TPSLimitBurst
	oldStarted, oldTPSLimit, oldTPSBurst := tpsLimit.started, tpsLimit.limit, tpsLimit.burst
	oldBucket := tpsLimit.bucket.Load()
	tpsLimit.mu.Unlock()
	defer func() {
		tpsLimit.mu.Lock()
		defer tpsLimit.mu.Unlock()
		ci.TPSLimit, ci.TPSLimitBurst = oldLimit, oldBurst
		tpsLimit.started, tpsLimit.limit, tpsLimit.burst = oldStarted, oldTPSLimit, oldTPSBurst
		tpsLimit.bucket.Store(oldBucket)
	}()

	set := func(main rc.Params) {
		t.Helper()
		_, err := rc.Calls.Get("options/set").Fn(ctx, rc.Params{"main": main})
		require.NoError(t, err)
	}

	// Nothing happens before the limiter is started, as StartLimitTPS
	// reads the limit itself
	tpsLimit.mu.Lock()
	tpsLimit.started = false
	tpsLimit.bucket.Store(nil)
	tpsLimit.mu.Unlock()
	set(rc.Params{"TPSLimit": 10})
	assert.Nil(t, tpsLimit.bucket.Load())

	// Once started the limiter is added, changed and removed
	ci.TPSLimit, ci.TPSLimitBurst = 0, 1
	StartLimitTPS(ctx)
	assert.Nil(t, tpsLimit.bucket.Load())
	set(rc.Params{"TPSLimit": 10})
	bucket := tpsLimit.bucket.Load()
	require.NotNil(t, bucket)
	assert.Equal(t, rate.Limit(10), bucket.Limit())
	assert.Equal(t, 1, bucket.Burst())
	set(rc.Params{"TPSLimit": 20, "TPSLimitBurst": 5})
	assert.Equal(t, bucket, tpsLimit.bucket.Load(), "limiter changed in place")
	assert.Equal(t, rate.Limit(20), bucket.Limit())
	assert.Equal(t, 5, bucket.Burst())
	set(rc.Params{"TPSLimitBurst": 0})
	assert.Equal(t, 1, bucket.Burst())
	set(rc.Params{"TPSLimit": 0})
	assert.Nil(t, tpsLimit.bucket.Load())

	// Changing the limit while transactions are waiting is safe
	set(rc.Params{"TPSLimit": 1000})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				LimitTPS(ctx)
			}
		})
	}
	for i := range 20 {
		set(rc.Params{"TPSLimit": 1000 + i%2*1000, "TPSLimitBurst": i % 3})
	}
	set(rc.Params{"TPSLimit": 0})
	wg.Wait()
}
