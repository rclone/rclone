package accounting

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"golang.org/x/time/rate"
)

// TokenBucket holds the global token bucket limiter
var TokenBucket tokenBucket

// TokenBucketSlot is the type to select which token bucket to use
type TokenBucketSlot int

// Slots for the token bucket
const (
	TokenBucketSlotAccounting TokenBucketSlot = iota
	TokenBucketSlotTransportRx
	TokenBucketSlotTransportTx
	TokenBucketSlots
)

type buckets [TokenBucketSlots]*rate.Limiter

// tokenBucket holds info about the rate limiters in use
type tokenBucket struct {
	mu            sync.RWMutex // protects the token bucket variables
	curr          buckets
	prev          buckets
	waitCtx       [TokenBucketSlots]context.Context
	waitCancel    [TokenBucketSlots]context.CancelFunc
	waitTurn      [TokenBucketSlots]chan struct{}
	toggledOff    bool
	currLimit     fs.BwTimeSlot
	started       bool           // set once StartTokenBucket has run
	bwLimit       fs.BwTimetable // the --bwlimit being followed
	tickerRunning bool           // set if the timetable ticker is running
}

func init() {
	fs.AddReloadHook(TokenBucket.reload)
}

// reload applies a changed --bwlimit, as set with the rc options/set.
//
// A limit set with core/bwlimit is left alone unless --bwlimit
// changes. This does nothing before StartTokenBucket, which reads
// --bwlimit itself.
func (tb *tokenBucket) reload(ci *fs.ConfigInfo) error {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if !tb.started || slices.Equal(tb.bwLimit, ci.BwLimit) {
		return nil
	}
	tb.bwLimit = slices.Clone(ci.BwLimit)
	tb._setLimit(tb.bwLimit.LimitAt(time.Now()), "Bandwidth limit changed")
	tb._startTicker()
	return nil
}

// _setLimit applies limit, logging why it changed.
//
// If the limit is toggled off, the change only becomes active on the
// next toggle, which exchanges tb.curr and tb.prev.
//
// Call with lock held
func (tb *tokenBucket) _setLimit(limit fs.BwTimeSlot, why string) {
	if limit.Bandwidth.IsSet() {
		newBuckets := newTokenBucket(limit.Bandwidth)
		if tb.toggledOff {
			tb.prev = newBuckets
			fs.Logf(nil, "%s. Limit will be set to %v Byte/s when toggled on again.", why, &limit.Bandwidth)
		} else {
			tb._setBuckets(newBuckets)
			fs.Logf(nil, "%s. Limit set to %v Byte/s", why, &limit.Bandwidth)
		}
	} else {
		if tb.toggledOff {
			tb.prev._setOff()
		} else {
			tb._setBuckets(buckets{})
		}
		fs.Logf(nil, "%s. Bandwidth limits disabled", why)
	}
	tb.currLimit = limit
}

// _startTicker starts a ticker to follow the --bwlimit timetable, if
// it has more than one entry and the ticker isn't running.
//
// Call with lock held
func (tb *tokenBucket) _startTicker() {
	// A single entry needs no ticker to update the bandwidth.
	if len(tb.bwLimit) <= 1 || tb.tickerRunning {
		return
	}
	tb.tickerRunning = true
	ticker := time.NewTicker(time.Minute)
	go func() {
		for range ticker.C {
			tb.mu.Lock()
			limitNow := tb.bwLimit.LimitAt(time.Now())
			if tb.currLimit.Bandwidth != limitNow.Bandwidth {
				tb._setLimit(limitNow, "Scheduled bandwidth change")
			}
			tb.mu.Unlock()
		}
	}()
}

// _setBuckets preserves earned tokens and outstanding reservations on a
// rate change. Disabling a slot also wakes its waiters.
//
// Call with lock held.
func (tb *tokenBucket) _setBuckets(next buckets) {
	for i, old := range tb.curr {
		n := next[i]
		switch {
		case n == nil:
			tb.curr[i] = nil
			if tb.waitCancel[i] != nil {
				tb.waitCancel[i]()
				tb.waitCancel[i] = nil
			}
			tb.waitCtx[i] = nil
			tb.waitTurn[i] = nil
		case old != nil:
			if old.Limit() != n.Limit() || old.Burst() != n.Burst() {
				now := time.Now()
				old.SetLimitAt(now, n.Limit())
				old.SetBurstAt(now, n.Burst())
			}
		default:
			tb.curr[i] = n
			tb.waitCtx[i], tb.waitCancel[i] = context.WithCancel(context.Background())
			tb.waitTurn[i] = make(chan struct{}, 1)
		}
	}
}

// Return true if limit is disabled
//
// Call with lock held
//
//nolint:unused // Don't include unused when running golangci-lint in case its on windows where this is not called
func (bs *buckets) _isOff() bool {
	for i := range bs {
		if bs[i] != nil {
			return false
		}
	}
	return true
}

// Disable the limits
//
// Call with lock held
func (bs *buckets) _setOff() {
	for i := range bs {
		bs[i] = nil
	}
}

const defaultMaxBurstSize = 4 * 1024 * 1024 // must be bigger than the biggest request
const tokenBucketBurstScale = (256 * 1024 * 1024) / defaultMaxBurstSize

func tokenBucketBurst(bandwidth fs.SizeSuffix) int {
	// Relate maxBurstSize to bandwidth limit
	// 4M gives 2.5 Gb/s on Windows
	// Use defaultMaxBurstSize up to 2GBit/s (256MiB/s) then scale
	maxBurstSize := max(bandwidth/tokenBucketBurstScale, defaultMaxBurstSize)
	maxBurstSize = min(maxBurstSize, fs.SizeSuffix(math.MaxInt))
	return int(maxBurstSize)
}

// tokenBucketEdgeBurst calculates the burst size for edge transport rate limiters.
// Scaling the burst size by 1/tokenBucketBurstScale provides smooth limiting at lower
// bandwidths while keeping timer sleep intervals above operating system timer granularity at higher rates.
func tokenBucketEdgeBurst(bandwidth fs.SizeSuffix) int {
	maxBurstSize := max(bandwidth/tokenBucketBurstScale, 1)
	maxBurstSize = min(maxBurstSize, fs.SizeSuffix(math.MaxInt))
	return int(maxBurstSize)
}

// newEmptyTokenBucketWithBurst creates a new rate limiter with the given burst size and empties it
func newEmptyTokenBucketWithBurst(bandwidth fs.SizeSuffix, maxBurstSize int) *rate.Limiter {
	tb := rate.NewLimiter(rate.Limit(bandwidth), maxBurstSize)
	if tb != nil {
		// empty the bucket
		err := tb.WaitN(context.Background(), maxBurstSize)
		if err != nil {
			fs.Errorf(nil, "Failed to empty token bucket: %v", err)
		}
	}
	return tb
}

// make a new empty token bucket with the bandwidth given
func newEmptyTokenBucket(bandwidth fs.SizeSuffix) *rate.Limiter {
	return newEmptyTokenBucketWithBurst(bandwidth, tokenBucketBurst(bandwidth))
}

// make a new empty token bucket with the bandwidth(s) given
func newTokenBucket(bandwidth fs.BwPair) (tbs buckets) {
	bandwidthAccounting := fs.SizeSuffix(-1)
	if bandwidth.Tx > 0 {
		tbs[TokenBucketSlotTransportTx] = newEmptyTokenBucketWithBurst(bandwidth.Tx, tokenBucketEdgeBurst(bandwidth.Tx))
		bandwidthAccounting = bandwidth.Tx
	}
	if bandwidth.Rx > 0 {
		tbs[TokenBucketSlotTransportRx] = newEmptyTokenBucketWithBurst(bandwidth.Rx, tokenBucketEdgeBurst(bandwidth.Rx))
		if bandwidth.Rx > bandwidthAccounting {
			bandwidthAccounting = bandwidth.Rx
		}
	}
	// Limit core bandwidth to max of Rx and Tx if both are limited
	if bandwidth.Tx > 0 && bandwidth.Rx > 0 {
		tbs[TokenBucketSlotAccounting] = newEmptyTokenBucket(bandwidthAccounting)
	}
	return tbs
}

// StartTokenBucket starts the token bucket if necessary
func (tb *tokenBucket) StartTokenBucket(ctx context.Context) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	ci := fs.GetConfig(ctx)
	tb.started = true
	tb.bwLimit = slices.Clone(ci.BwLimit)
	tb.currLimit = tb.bwLimit.LimitAt(time.Now())
	if tb.currLimit.Bandwidth.IsSet() {
		tb._setBuckets(newTokenBucket(tb.currLimit.Bandwidth))
		fs.Infof(nil, "Starting bandwidth limiter at %v Byte/s", &tb.currLimit.Bandwidth)
	} else {
		tb._setBuckets(buckets{})
	}

	// Start the SIGUSR2 signal handler to toggle bandwidth.
	// This function does nothing in windows systems.
	tb.startSignalHandler()
}

// StartTokenTicker creates a ticker to update the bandwidth limiter every
// minute if --bwlimit is a timetable.
func (tb *tokenBucket) StartTokenTicker(_ context.Context) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb._startTicker()
}

// tokenBucketWaitStep returns the maximum number of bytes to wait for in a
// single WaitN call: bounded by t.Burst() and paced to ~1/tokenBucketBurstScale
// (~15.6ms) of the limiter rate so rate changes take effect promptly without
// dropping below OS timer granularity.
func tokenBucketWaitStep(t *rate.Limiter) int {
	burst := t.Burst()
	if burst <= 0 {
		return 0
	}
	limit := t.Limit()
	if limit <= 0 || limit == rate.Inf {
		return burst
	}
	step := limit / tokenBucketBurstScale
	if step < 1 {
		return 1
	}
	if step >= rate.Limit(burst) {
		return burst
	}
	return int(step)
}

// LimitBandwidth waits for n bytes at the current bandwidth limit.
// Only one step per slot can be reserved ahead of time. Queued callers
// pick up any new rate before reserving their next step.
func (tb *tokenBucket) LimitBandwidth(i TokenBucketSlot, n int) {
	for n > 0 {
		tb.mu.RLock()
		turn, ctx := tb.waitTurn[i], tb.waitCtx[i]
		tb.mu.RUnlock()
		if turn == nil {
			return
		}
		select {
		case turn <- struct{}{}:
		case <-ctx.Done():
			continue
		}

		// Keep the burst check and reservation together, but drop the
		// configuration lock before waiting for the reserved tokens.
		tb.mu.RLock()
		t := tb.curr[i]
		if turn != tb.waitTurn[i] || t == nil {
			tb.mu.RUnlock()
			<-turn
			continue
		}
		step := min(n, tokenBucketWaitStep(t))
		if step <= 0 {
			tb.mu.RUnlock()
			<-turn
			return
		}
		now := time.Now()
		reservation := t.ReserveN(now, step)
		tb.mu.RUnlock()
		if !reservation.OK() {
			<-turn
			return
		}
		if delay := reservation.DelayFrom(now); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				reservation.Cancel()
				<-turn
				continue
			case <-timer.C:
			}
		}
		<-turn
		n -= step
	}
}

// waitLimiter sleeps for the passage of n bytes using the limiter, chunking into burst-sized slices.
func waitLimiter(t *rate.Limiter, n int) {
	if t == nil {
		return
	}
	for n > 0 {
		burst := t.Burst()
		if burst <= 0 {
			return
		}
		toWait := min(n, burst)
		if err := t.WaitN(context.Background(), toWait); err != nil {
			fs.Errorf(nil, "Token bucket error: %v", err)
			return
		}
		n -= toWait
	}
}

// SetBwLimit sets the current bandwidth limit
func (tb *tokenBucket) SetBwLimit(bandwidth fs.BwPair) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if bandwidth.IsSet() {
		tb._setBuckets(newTokenBucket(bandwidth))
		fs.Logf(nil, "Bandwidth limit set to %v", bandwidth)
	} else {
		tb._setBuckets(buckets{})
		fs.Logf(nil, "Bandwidth limit reset to unlimited")
	}
}

// read and set the bandwidth limits
func (tb *tokenBucket) rcBwlimit(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	if in["rate"] != nil {
		bwlimit, err := in.GetString("rate")
		if err != nil {
			return out, err
		}
		var bws fs.BwTimetable
		err = bws.Set(bwlimit)
		if err != nil {
			return out, fmt.Errorf("bad bwlimit: %w", err)
		}
		if len(bws) != 1 {
			return out, errors.New("need exactly 1 bandwidth setting")
		}
		bw := bws[0]
		tb.SetBwLimit(bw.Bandwidth)
	}
	tb.mu.RLock()
	bytesPerSecond := int64(-1)
	if tb.curr[TokenBucketSlotAccounting] != nil {
		bytesPerSecond = int64(tb.curr[TokenBucketSlotAccounting].Limit())
	}
	var bp = fs.BwPair{Tx: -1, Rx: -1}
	if tb.curr[TokenBucketSlotTransportTx] != nil {
		bp.Tx = fs.SizeSuffix(tb.curr[TokenBucketSlotTransportTx].Limit())
	}
	if tb.curr[TokenBucketSlotTransportRx] != nil {
		bp.Rx = fs.SizeSuffix(tb.curr[TokenBucketSlotTransportRx].Limit())
	}
	tb.mu.RUnlock()
	out = rc.Params{
		"rate":             bp.String(),
		"bytesPerSecond":   bytesPerSecond,
		"bytesPerSecondTx": int64(bp.Tx),
		"bytesPerSecondRx": int64(bp.Rx),
	}
	return out, nil
}

// Remote control for the token bucket
func init() {
	rc.Add(rc.Call{
		Path:  "core/bwlimit",
		Fn:    TokenBucket.rcBwlimit,
		Title: "Set the bandwidth limit.",
		Help: `
This sets the bandwidth limit in force to the string passed in, or
returns it if no rate is passed. This should be a single bandwidth
limit entry or a pair of upload:download bandwidth.

This overrides the limit without changing the --bwlimit option, so a
--bwlimit timetable stays in place and replaces the override at its
next change. Changing --bwlimit itself with options/set also replaces
it. To change --bwlimit, including setting a timetable, use
options/set instead, eg

    rclone rc options/set --json '{"main": {"BwLimit": "08:00,512k 19:00,off"}}'

Eg

    rclone rc core/bwlimit rate=off
    {
        "bytesPerSecond": -1,
        "bytesPerSecondTx": -1,
        "bytesPerSecondRx": -1,
        "rate": "off"
    }
    rclone rc core/bwlimit rate=1M
    {
        "bytesPerSecond": 1048576,
        "bytesPerSecondTx": 1048576,
        "bytesPerSecondRx": 1048576,
        "rate": "1M"
    }
    rclone rc core/bwlimit rate=1M:100k
    {
        "bytesPerSecond": 1048576,
        "bytesPerSecondTx": 1048576,
        "bytesPerSecondRx": 131072,
        "rate": "1M"
    }


If the rate parameter is not supplied then the bandwidth limit in
force is returned. This takes into account the --bwlimit timetable,
any override and toggling the limit with SIGUSR2, unlike options/get
which returns the --bwlimit option.

    rclone rc core/bwlimit
    {
        "bytesPerSecond": 1048576,
        "bytesPerSecondTx": 1048576,
        "bytesPerSecondRx": 1048576,
        "rate": "1M"
    }

The format of the parameter is exactly the same as passed to --bwlimit
except only one bandwidth may be specified.

In either case "rate" is returned as a human-readable string, and
"bytesPerSecond" is returned as a number.
`,
	})
}
