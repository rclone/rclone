package odrvcookie

import (
	"sync"
	"time"
)

// CookieRenew holds information for the renew
type CookieRenew struct {
	timer    *time.Ticker
	renewFn  func()
	done     chan struct{}
	stopOnce sync.Once
}

// NewRenew returns and starts a CookieRenew which calls renewFn every
// interval until Stop is called.
//
// renewFn must not refer to the owner of the CookieRenew if the owner
// stops it when it is garbage collected.
func NewRenew(interval time.Duration, renewFn func()) *CookieRenew {
	renew := CookieRenew{
		timer:   time.NewTicker(interval),
		renewFn: renewFn,
		done:    make(chan struct{}),
	}
	go renew.Renew()
	return &renew
}

// Renew calls the renewFn for every tick until Stop is called
func (c *CookieRenew) Renew() {
	for {
		select {
		case <-c.timer.C: // wait for tick
			c.renewFn()
		case <-c.done:
			return
		}
	}
}

// Stop stops renewing. It is safe to call more than once.
func (c *CookieRenew) Stop() {
	c.stopOnce.Do(func() {
		c.timer.Stop()
		close(c.done)
	})
}
