package fs

import (
	"cmp"
	"context"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"unsafe"
	"weak"
)

// liveBackend is a backend made by NewFs which may not have been shut
// down yet
type liveBackend struct {
	typ  reflect.Type // the type the backend's pointer points to
	seq  uint64       // order the backends were made in
	shut bool         // set once Shutdown has been called
}

// liveBackends holds every backend made by NewFs which hasn't been
// garbage collected yet.
//
// It only holds weak pointers, so it doesn't keep any backend alive.
var liveBackends struct {
	mu       sync.Mutex
	seq      uint64
	backends map[weak.Pointer[byte]]*liveBackend
}

// backendKey returns the key for f in liveBackends, or false if f
// can't be tracked because it isn't a pointer to something with a
// size.
func backendKey(f Fs) (key weak.Pointer[byte], typ reflect.Type, ptr *byte, ok bool) {
	v := reflect.ValueOf(f)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Type().Elem().Size() == 0 {
		return key, nil, nil, false
	}
	ptr = (*byte)(v.UnsafePointer())
	return weak.Make(ptr), v.Type().Elem(), ptr, true
}

// ShutdownAtExit arranges for ShutdownAll to shut f down if it is
// still alive at exit.
//
// NewFs does this for every backend it makes, so this is only needed
// for a backend made some other way. Calling it more than once for
// the same backend does nothing.
func ShutdownAtExit(f Fs) {
	if _, ok := f.(Shutdowner); !ok {
		return
	}
	key, typ, ptr, ok := backendKey(f)
	if !ok {
		return
	}
	liveBackends.mu.Lock()
	defer liveBackends.mu.Unlock()
	if liveBackends.backends == nil {
		liveBackends.backends = make(map[weak.Pointer[byte]]*liveBackend)
	}
	if _, found := liveBackends.backends[key]; found {
		return
	}
	liveBackends.seq++
	liveBackends.backends[key] = &liveBackend{typ: typ, seq: liveBackends.seq}
	runtime.AddCleanup(ptr, removeLiveBackend, key)
}

// removeLiveBackend removes a garbage collected backend from liveBackends
func removeLiveBackend(key weak.Pointer[byte]) {
	liveBackends.mu.Lock()
	defer liveBackends.mu.Unlock()
	delete(liveBackends.backends, key)
}

// shutdownOnce calls shutdown for f unless f was made by NewFs and has
// been shut down already.
func shutdownOnce(ctx context.Context, f Fs, shutdown func(ctx context.Context) error) error {
	if key, _, _, ok := backendKey(f); ok {
		liveBackends.mu.Lock()
		b := liveBackends.backends[key]
		if b != nil {
			if b.shut {
				liveBackends.mu.Unlock()
				return nil
			}
			b.shut = true
		}
		liveBackends.mu.Unlock()
	}
	return shutdown(ctx)
}

// Shutdown calls Shutdown on f if it implements Shutdowner.
//
// A backend made by NewFs is only shut down once, so this does
// nothing if it has been shut down already.
func Shutdown(ctx context.Context, f Fs) error {
	do, ok := f.(Shutdowner)
	if !ok {
		return nil
	}
	return shutdownOnce(ctx, f, do.Shutdown)
}

// ShutdownAll calls Shutdown on every backend made by NewFs or passed
// to ShutdownAtExit which is still alive and hasn't been shut down,
// newest first, so a wrapping backend is shut down before the backend
// it wraps.
//
// It is for use when rclone exits. Backends are unusable afterwards.
func ShutdownAll(ctx context.Context) {
	type backend struct {
		f   Fs
		seq uint64
	}
	var backends []backend
	liveBackends.mu.Lock()
	for key, b := range liveBackends.backends {
		ptr := key.Value()
		if ptr == nil || b.shut {
			continue
		}
		f := reflect.NewAt(b.typ, unsafe.Pointer(ptr)).Interface().(Fs)
		backends = append(backends, backend{f: f, seq: b.seq})
	}
	liveBackends.mu.Unlock()
	slices.SortFunc(backends, func(a, b backend) int {
		return cmp.Compare(b.seq, a.seq)
	})
	for _, b := range backends {
		_ = CountError(ctx, Shutdown(ctx, b.f))
	}
}
