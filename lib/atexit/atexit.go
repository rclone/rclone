// Package atexit provides handling for functions you want called when
// the program exits unexpectedly due to a signal.
//
// You should also make sure you call Run in the normal exit path.
package atexit

import (
	"os"
	"os/signal"
	"sync"
	"sync/atomic"

	"github.com/rclone/rclone/fs"
)

var (
	fns             = make(map[FnHandle]bool)
	fnsMutex        sync.Mutex
	exitChan        chan os.Signal
	exitOnce        sync.Once
	registerOnce    sync.Once
	signalled       atomic.Int32
	runCalled       atomic.Int32
	gracefulFns     = make(map[FnHandle]bool)
	gracefulMu      sync.Mutex
	gracefulChan    chan os.Signal
	gracefulOnce    sync.Once
	gracefulStopped atomic.Bool
)

// FnHandle is the type of the handle returned by function `Register`
// that can be used to unregister an at-exit function
type FnHandle *func()

// Register a function to be called on exit.
// Returns a handle which can be used to unregister the function with `Unregister`.
func Register(fn func()) FnHandle {
	if running() {
		return nil
	}
	fnsMutex.Lock()
	fns[&fn] = true
	fnsMutex.Unlock()

	// Run AtExit handlers on exitSignals so everything gets tidied up properly
	registerOnce.Do(func() {
		exitChan = make(chan os.Signal, 1)
		signal.Notify(exitChan, exitSignals...)
		go func() {
			sig := <-exitChan
			if sig == nil {
				return
			}
			signal.Stop(exitChan)
			signalled.Store(1)
			fs.Infof(nil, "Signal received: %s", sig)
			Run()
			fs.Infof(nil, "Exiting...")
			os.Exit(exitCode(sig))
		}()
	})

	return &fn
}

// Signalled returns true if an exit signal has been received
func Signalled() bool {
	return signalled.Load() != 0
}

// running returns true if run has been called
func running() bool {
	return runCalled.Load() != 0
}

// Unregister a function using the handle returned by `Register`
func Unregister(handle FnHandle) {
	if running() {
		return
	}
	fnsMutex.Lock()
	defer fnsMutex.Unlock()
	delete(fns, handle)
}

// IgnoreSignals disables the signal handler and prevents Run from being executed automatically
func IgnoreSignals() {
	if running() {
		return
	}
	registerOnce.Do(func() {})
	if exitChan != nil {
		signal.Stop(exitChan)
		close(exitChan)
		exitChan = nil
	}
	gracefulOnce.Do(func() {})
	gracefulMu.Lock()
	if gracefulChan != nil {
		signal.Stop(gracefulChan)
		close(gracefulChan)
		gracefulChan = nil
	}
	gracefulMu.Unlock()
}

// StartGracefulSignalHandler starts listening for graceful stop signals (SIGUSR1 on Unix).
func StartGracefulSignalHandler() {
	if running() || len(gracefulSignals) == 0 {
		return
	}
	gracefulOnce.Do(func() {
		ch := make(chan os.Signal, 1)
		gracefulMu.Lock()
		gracefulChan = ch
		gracefulMu.Unlock()
		signal.Notify(ch, gracefulSignals...)
		go func() {
			for sig := range ch {
				fs.Infof(nil, "Signal received: %s - requesting graceful stop", sig)
				GracefulStop()
			}
		}()
	})
}

// RegisterGraceful registers a function to be called when a graceful stop is requested.
// Returns a handle which can be passed to UnregisterGraceful.
func RegisterGraceful(fn func()) FnHandle {
	StartGracefulSignalHandler()
	gracefulMu.Lock()
	gracefulFns[&fn] = true
	gracefulMu.Unlock()
	return &fn
}

// UnregisterGraceful unregisters a function previously registered with RegisterGraceful.
func UnregisterGraceful(handle FnHandle) {
	if handle == nil {
		return
	}
	gracefulMu.Lock()
	delete(gracefulFns, handle)
	gracefulMu.Unlock()
}

// GracefulStop marks a graceful stop as requested and invokes all registered handlers.
func GracefulStop() {
	gracefulStopped.Store(true)
	gracefulMu.Lock()
	snapshot := make([]func(), 0, len(gracefulFns))
	for fnHandle := range gracefulFns {
		snapshot = append(snapshot, *fnHandle)
	}
	gracefulMu.Unlock()
	for _, fn := range snapshot {
		fn()
	}
}

// GracefulStopped reports whether a graceful stop has been requested.
func GracefulStopped() bool {
	return gracefulStopped.Load()
}

// ResetGraceful resets the graceful stop flag. Intended for use in tests.
func ResetGraceful() {
	gracefulStopped.Store(false)
}

// Run all the at exit functions if they haven't been run already
func Run() {
	runCalled.Store(1)
	// Take the lock here (not inside the exitOnce) so we wait
	// until the exit handlers have run before any calls to Run()
	// return.
	fnsMutex.Lock()
	defer fnsMutex.Unlock()
	exitOnce.Do(func() {
		for fnHandle := range fns {
			(*fnHandle)()
		}
	})
}

// OnError registers fn with atexit and returns a function which
// runs fn() if *perr != nil and deregisters fn
//
// It should be used in a defer statement normally so
//
//	defer OnError(&err, cancelFunc)()
//
// So cancelFunc will be run if the function exits with an error or
// at exit.
//
// cancelFunc will only be run once.
func OnError(perr *error, fn func()) func() {
	var once sync.Once
	onceFn := func() {
		once.Do(fn)
	}
	handle := Register(onceFn)
	return func() {
		defer Unregister(handle)
		if *perr != nil {
			onceFn()
		}
	}

}
