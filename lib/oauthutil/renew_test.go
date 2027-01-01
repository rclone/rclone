package oauthutil

import (
	"context"
	"encoding/json"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
)

func newTestTokenSource(t *testing.T) *TokenSource {
	t.Helper()
	tok, err := json.Marshal(map[string]any{
		"access_token":  "A",
		"token_type":    "bearer",
		"refresh_token": "R",
		"expiry":        time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, ts, err := NewClient(context.Background(), "repro", configmap.Simple{"token": string(tok)},
		&Config{TokenURL: "https://127.0.0.1:1/token"})
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// Shutdown before the renewOnExpiry goroutine calls OnExpiry must not panic.
func TestShutdownBeforeRenewerStarts(t *testing.T) {
	for i := 0; i < 1000; i++ {
		NewRenew("repro", newTestTokenSource(t), func() error { return nil }).Shutdown()
	}
}

// Shutdown must not race OnExpiry's write of expiryTimer.
func TestShutdownRacesOnExpiry(t *testing.T) {
	r := NewRenew("repro", newTestTokenSource(t), func() error { return nil })
	time.Sleep(50 * time.Millisecond)
	r.Shutdown()
}

// expire makes the token source signal that its token has expired
func expire(ts *TokenSource) {
	ts.OnExpiry() // make sure the timer exists
	ts.mu.Lock()
	ts.expiryTimer.Reset(0)
	ts.mu.Unlock()
}

// The token is renewed on expiry only while uploads are in progress.
func TestRenewOnlyWhileUploading(t *testing.T) {
	ts := newTestTokenSource(t)
	var runs atomic.Int32
	r := NewRenew("test", ts, func() error {
		runs.Add(1)
		return nil
	})
	defer r.Shutdown()

	expire(ts)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(0), runs.Load(), "renewed with no uploads")

	r.Start()
	r.Start()
	expire(ts)
	assert.Eventually(t, func() bool { return runs.Load() == 1 }, 5*time.Second, time.Millisecond)
	r.Stop()
	expire(ts)
	assert.Eventually(t, func() bool { return runs.Load() == 2 }, 5*time.Second, time.Millisecond)

	r.Stop()
	expire(ts)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(2), runs.Load(), "renewed after uploads finished")

	// Shutdown stops renewal even with uploads in progress. The
	// renewer may still renew an expiry signalled before Shutdown, so
	// let that settle before counting.
	r.Start()
	r.Shutdown()
	time.Sleep(50 * time.Millisecond)
	runsAtShutdown := runs.Load()
	expire(ts)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, runsAtShutdown, runs.Load(), "renewed after Shutdown")
	r.Stop()
}

// A backend which renews its token can be garbage collected when no
// uploads are in progress, although its renewer refers to it.
func TestRenewIdleCanBeCollected(t *testing.T) {
	type backend struct {
		renew *Renew
	}
	collected := make(chan struct{})
	makeBackend := func(uploads int) {
		f := &backend{}
		f.renew = NewRenew("test", newTestTokenSource(t), func() error {
			_ = f
			return nil
		})
		for range uploads {
			f.renew.Start()
			f.renew.Stop()
		}
		runtime.AddCleanup(f, func(chan struct{}) { close(collected) }, collected)
	}
	makeBackend(2)
	for range 100 {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("idle backend was not garbage collected")
}
