package atexit

import (
	"os"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/lib/exitcode"
	"github.com/stretchr/testify/assert"
)

type fakeSignal struct{}

func (*fakeSignal) String() string {
	return "fake"
}

func (*fakeSignal) Signal() {
}

var _ os.Signal = (*fakeSignal)(nil)

func TestExitCode(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "plan9":
		for _, i := range []os.Signal{
			os.Interrupt,
			os.Kill,
		} {
			assert.Equal(t, exitCode(i), exitcode.UncategorizedError)
		}

	default:
		// SIGINT (2) and SIGKILL (9) are portable numbers specified by POSIX.
		assert.Equal(t, exitCode(os.Interrupt), 128+2)
		assert.Equal(t, exitCode(os.Kill), 128+9)
	}

	// Never a real signal
	assert.Equal(t, exitCode(&fakeSignal{}), exitcode.UncategorizedError)
}

func TestGracefulStop(t *testing.T) {
	t.Cleanup(ResetGraceful)

	var called atomic.Int32
	var unregistered atomic.Int32

	h1 := RegisterGraceful(func() {
		called.Add(1)
	})
	defer UnregisterGraceful(h1)

	h2 := RegisterGraceful(func() {
		unregistered.Add(1)
	})
	UnregisterGraceful(h2)

	assert.False(t, GracefulStopped())
	GracefulStop()
	assert.True(t, GracefulStopped())
	assert.Equal(t, int32(1), called.Load())
	assert.Equal(t, int32(0), unregistered.Load())

	ResetGraceful()
	assert.False(t, GracefulStopped())
}
