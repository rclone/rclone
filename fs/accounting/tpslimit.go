package accounting

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/rclone/rclone/fs"
	"golang.org/x/time/rate"
)

// tpsLimit limits the number of http transactions per second
var tpsLimit struct {
	mu      sync.Mutex
	started bool                         // set once StartLimitTPS has run
	limit   float64                      // --tpslimit in use
	burst   int                          // --tpslimit-burst in use
	bucket  atomic.Pointer[rate.Limiter] // nil if not limiting
}

func init() {
	fs.AddReloadHook(reloadLimitTPS)
}

// reloadLimitTPS applies --tpslimit and --tpslimit-burst if they have
// changed. This does nothing before StartLimitTPS, which reads them
// itself.
func reloadLimitTPS(ci *fs.ConfigInfo) error {
	tpsLimit.mu.Lock()
	defer tpsLimit.mu.Unlock()
	if !tpsLimit.started || (tpsLimit.limit == ci.TPSLimit && tpsLimit.burst == ci.TPSLimitBurst) {
		return nil
	}
	_setLimitTPS(ci, "Transaction limiter changed")
	return nil
}

// _setLimitTPS sets the limiter from ci, logging why - call with the
// lock held.
func _setLimitTPS(ci *fs.ConfigInfo, why string) {
	tpsLimit.limit, tpsLimit.burst = ci.TPSLimit, ci.TPSLimitBurst
	bucket := tpsLimit.bucket.Load()
	if ci.TPSLimit <= 0 {
		if bucket != nil {
			tpsLimit.bucket.Store(nil)
			fs.Infof(nil, "Transaction limiter disabled")
		}
		return
	}
	burst := max(ci.TPSLimitBurst, 1)
	if bucket == nil {
		tpsLimit.bucket.Store(rate.NewLimiter(rate.Limit(ci.TPSLimit), burst))
	} else {
		// Change the limiter in place so transactions waiting on
		// it pick up the new limit
		bucket.SetLimit(rate.Limit(ci.TPSLimit))
		bucket.SetBurst(burst)
	}
	fs.Infof(nil, "%s: max %g transactions/s with burst %d", why, ci.TPSLimit, burst)
}

// StartLimitTPS starts the token bucket for transactions per second
// limiting if necessary
func StartLimitTPS(ctx context.Context) {
	ci := fs.GetConfig(ctx)
	tpsLimit.mu.Lock()
	defer tpsLimit.mu.Unlock()
	tpsLimit.started = true
	_setLimitTPS(ci, "Starting transaction limiter")
}

// LimitTPS limits the number of transactions per second if enabled.
// It should be called once per transaction.
func LimitTPS(ctx context.Context) {
	if bucket := tpsLimit.bucket.Load(); bucket != nil {
		tbErr := bucket.Wait(ctx)
		if tbErr != nil && tbErr != context.Canceled {
			fs.Errorf(nil, "HTTP token bucket error: %v", tbErr)
		}
	}
}
