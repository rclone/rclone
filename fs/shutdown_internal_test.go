package fs

import (
	"context"
	"errors"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/hash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shutdownFs is a minimal backend which records when it is shut down
type shutdownFs struct {
	name     string
	features *Features
	shutdown *[]string // names in the order Shutdown was called
}

var errShutdownFsNotImplemented = errors.New("not implemented")

func (f *shutdownFs) Name() string                        { return f.name }
func (f *shutdownFs) Root() string                        { return "" }
func (f *shutdownFs) String() string                      { return f.name }
func (f *shutdownFs) Precision() time.Duration            { return time.Second }
func (f *shutdownFs) Hashes() hash.Set                    { return hash.Set(hash.None) }
func (f *shutdownFs) Features() *Features                 { return f.features }
func (f *shutdownFs) Mkdir(context.Context, string) error { return nil }
func (f *shutdownFs) Rmdir(context.Context, string) error { return nil }
func (f *shutdownFs) List(context.Context, string) (DirEntries, error) {
	return nil, errShutdownFsNotImplemented
}
func (f *shutdownFs) NewObject(context.Context, string) (Object, error) {
	return nil, errShutdownFsNotImplemented
}
func (f *shutdownFs) Put(context.Context, io.Reader, ObjectInfo, ...OpenOption) (Object, error) {
	return nil, errShutdownFsNotImplemented
}
func (f *shutdownFs) Shutdown(context.Context) error {
	*f.shutdown = append(*f.shutdown, f.name)
	return nil
}

// newShutdownFs makes a shutdownFs and adds it to liveBackends as
// NewFs does
func newShutdownFs(name string, shutdown *[]string) *shutdownFs {
	f := &shutdownFs{name: name, shutdown: shutdown}
	f.features = (&Features{}).Fill(context.Background(), f)
	ShutdownAtExit(f)
	return f
}

// resetLiveBackends empties liveBackends for the duration of the test
func resetLiveBackends(t *testing.T) {
	liveBackends.mu.Lock()
	old := liveBackends.backends
	liveBackends.backends = nil
	liveBackends.mu.Unlock()
	t.Cleanup(func() {
		liveBackends.mu.Lock()
		liveBackends.backends = old
		liveBackends.mu.Unlock()
	})
}

func TestShutdownOnce(t *testing.T) {
	resetLiveBackends(t)
	ctx := context.Background()
	var shutdown []string
	f := newShutdownFs("a", &shutdown)

	require.NoError(t, f.Features().Shutdown(ctx))
	require.NoError(t, f.Features().Shutdown(ctx))
	require.NoError(t, Shutdown(ctx, f))
	assert.Equal(t, []string{"a"}, shutdown)

	// A backend not made by NewFs is shut down every time
	g := &shutdownFs{name: "g", shutdown: &shutdown}
	g.features = (&Features{}).Fill(ctx, g)
	require.NoError(t, g.Features().Shutdown(ctx))
	require.NoError(t, Shutdown(ctx, g))
	assert.Equal(t, []string{"a", "g", "g"}, shutdown)
	runtime.KeepAlive(f)
}

func TestShutdownAll(t *testing.T) {
	resetLiveBackends(t)
	ctx := context.Background()
	var shutdown []string
	a := newShutdownFs("a", &shutdown)
	b := newShutdownFs("b", &shutdown)
	c := newShutdownFs("c", &shutdown)

	// b is shut down already so isn't shut down again
	require.NoError(t, Shutdown(ctx, b))
	shutdown = nil

	// The rest are shut down newest first
	ShutdownAll(ctx)
	assert.Equal(t, []string{"c", "a"}, shutdown)

	// Nothing is shut down twice
	ShutdownAll(ctx)
	assert.Equal(t, []string{"c", "a"}, shutdown)
	runtime.KeepAlive([]Fs{a, b, c})
}

func TestShutdownAllCollected(t *testing.T) {
	resetLiveBackends(t)
	ctx := context.Background()
	var shutdown []string
	func() {
		_ = newShutdownFs("dropped", &shutdown)
	}()
	kept := newShutdownFs("kept", &shutdown)

	// The dropped backend is removed once it has been collected
	deadline := time.Now().Add(10 * time.Second)
	for {
		runtime.GC()
		liveBackends.mu.Lock()
		n := len(liveBackends.backends)
		liveBackends.mu.Unlock()
		if n == 1 {
			break
		}
		require.True(t, time.Now().Before(deadline), "dropped backend not removed from liveBackends")
		time.Sleep(10 * time.Millisecond)
	}

	ShutdownAll(ctx)
	assert.Equal(t, []string{"kept"}, shutdown)
	runtime.KeepAlive(kept)
}
