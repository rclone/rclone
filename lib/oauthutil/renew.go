package oauthutil

import (
	"sync"

	"github.com/rclone/rclone/fs"
)

// Renew allows tokens to be renewed on expiry if uploads are in progress.
//
// It only runs a goroutine while uploads are in progress, so an idle
// backend isn't kept alive by its renewer.
type Renew struct {
	name     string        // name to use in logs
	ts       *TokenSource  // token source that needs renewing
	run      func() error  // a transaction to run to renew the token on
	mu       sync.Mutex    // protects the fields below
	uploads  int           // number of uploads in progress
	stop     chan struct{} // closed to stop the renewer goroutine, nil if it isn't running
	shutdown bool          // set once Shutdown has been called
}

// NewRenew creates a new Renew struct which renews the token whenever
// it expires while uploads are in progress. It uses the run() call
// to run a transaction to do this.
func NewRenew(name string, ts *TokenSource, run func() error) *Renew {
	return &Renew{
		name: name,
		ts:   ts,
		run:  run,
	}
}

// renewOnExpiry renews the token whenever it expires until stop is
// closed. Useful when there are lots of uploads in progress and the
// token doesn't get renewed. Amazon seem to cancel your uploads if you
// don't renew your token for 2hrs.
func (r *Renew) renewOnExpiry(stop <-chan struct{}) {
	expiry := r.ts.OnExpiry()
	for {
		select {
		case <-expiry:
		case <-stop:
			return
		}
		r.mu.Lock()
		uploads := r.uploads
		select {
		case <-stop:
			// Signal the expiry again so the next renewer, which
			// may already be running, doesn't miss it
			if !r.shutdown {
				r.ts.mu.Lock()
				r.ts.expiryTimer.Reset(0)
				r.ts.mu.Unlock()
			}
			r.mu.Unlock()
			return
		default:
		}
		r.mu.Unlock()
		fs.Debugf(r.name, "Background refresher detected expired token - %d uploads in progress - refreshing", uploads)
		// Do a transaction
		err := r.run()
		if err != nil {
			fs.Errorf(r.name, "Background token refresher failed: %v", err)
		}
	}
}

// Start should be called before starting an upload
func (r *Renew) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploads++
	if r.uploads > 0 && r.stop == nil && !r.shutdown {
		r.stop = make(chan struct{})
		go r.renewOnExpiry(r.stop)
	}
}

// Stop should be called after finishing an upload
func (r *Renew) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploads--
	if r.uploads <= 0 {
		r._stopRenewer()
	}
}

// _stopRenewer stops the renewer goroutine if running - call with the
// lock held
func (r *Renew) _stopRenewer() {
	if r.stop != nil {
		close(r.stop)
		r.stop = nil
	}
}

// Invalidate invalidates the token source
func (r *Renew) Invalidate() {
	r.ts.Invalidate()
}

// Expire expires the token source
func (r *Renew) Expire() error {
	return r.ts.Expire()
}

// Shutdown stops the timer and no more renewal will take place.
func (r *Renew) Shutdown() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.shutdown = true
	r._stopRenewer()
	r.mu.Unlock()
	if r.ts != nil {
		// expiryTimer is created under ts.mu by OnExpiry; may still be nil.
		r.ts.mu.Lock()
		if r.ts.expiryTimer != nil {
			r.ts.expiryTimer.Stop()
		}
		r.ts.mu.Unlock()
	}
}
