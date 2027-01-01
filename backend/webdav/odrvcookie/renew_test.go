package odrvcookie

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRenewStop(t *testing.T) {
	var calls atomic.Int32
	r := NewRenew(time.Millisecond, func() { calls.Add(1) })
	assert.Eventually(t, func() bool { return calls.Load() >= 2 }, 5*time.Second, time.Millisecond)
	r.Stop()
	r.Stop() // safe to call twice
	stopped := calls.Load()
	time.Sleep(20 * time.Millisecond)
	assert.LessOrEqual(t, calls.Load(), stopped+1, "renewing after Stop")
}
