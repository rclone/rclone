package cache

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	called      = 0
	errSentinel = errors.New("an error")
)

func mockNewFs(t *testing.T) func(ctx context.Context, path string) (fs.Fs, error) {
	called = 0
	create := func(ctx context.Context, path string) (f fs.Fs, err error) {
		assert.Equal(t, 0, called)
		called++
		switch path {
		case "mock:/":
			return mockfs.NewFs(ctx, "mock", "/", nil)
		case "mock:/file.txt", "mock:file.txt", "mock:/file2.txt", "mock:file2.txt":
			fMock, err := mockfs.NewFs(ctx, "mock", "/", nil)
			require.NoError(t, err)
			return fMock, fs.ErrorIsFile
		case "mock:/error":
			return nil, errSentinel
		}
		t.Fatalf("Unknown path %q", path)
		panic("unreachable")
	}
	t.Cleanup(Clear)
	return create
}

func TestGet(t *testing.T) {
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	f, err := GetFn(context.Background(), "mock:/", create)
	require.NoError(t, err)

	assert.Equal(t, 1, Entries())

	f2, err := GetFn(context.Background(), "mock:/", create)
	require.NoError(t, err)

	assert.Equal(t, f, f2)
}

func TestGetFile(t *testing.T) {
	defer ClearMappings()
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	f, err := GetFn(context.Background(), "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	require.NotNil(t, f)

	assert.Equal(t, 1, Entries())

	f2, err := GetFn(context.Background(), "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	require.NotNil(t, f2)

	assert.Equal(t, f, f2)

	// check it is also found when referred to by parent name
	f2, err = GetFn(context.Background(), "mock:/", create)
	require.Nil(t, err)
	require.NotNil(t, f2)

	assert.Equal(t, f, f2)
}

func TestGetFile2(t *testing.T) {
	defer ClearMappings()
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	f, err := GetFn(context.Background(), "mock:file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	require.NotNil(t, f)

	assert.Equal(t, 1, Entries())

	f2, err := GetFn(context.Background(), "mock:file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	require.NotNil(t, f2)

	assert.Equal(t, f, f2)

	// check it is also found when referred to by parent name
	f2, err = GetFn(context.Background(), "mock:/", create)
	require.Nil(t, err)
	require.NotNil(t, f2)

	assert.Equal(t, f, f2)
}

func TestGetError(t *testing.T) {
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	f, err := GetFn(context.Background(), "mock:/error", create)
	require.Equal(t, errSentinel, err)
	require.Equal(t, nil, f)

	assert.Equal(t, 0, Entries())
}

func TestPutErr(t *testing.T) {
	create := mockNewFs(t)

	f, err := mockfs.NewFs(context.Background(), "mock", "", nil)
	require.NoError(t, err)

	assert.Equal(t, 0, Entries())

	PutErr("mock:/", f, fs.ErrorNotFoundInConfigFile)

	assert.Equal(t, 1, Entries())

	fNew, err := GetFn(context.Background(), "mock:/", create)
	require.True(t, errors.Is(err, fs.ErrorNotFoundInConfigFile))
	require.Equal(t, f, fNew)

	assert.Equal(t, 1, Entries())

	// Check canonicalisation

	PutErr("mock:/file.txt", f, fs.ErrorNotFoundInConfigFile)

	fNew, err = GetFn(context.Background(), "mock:/file.txt", create)
	require.True(t, errors.Is(err, fs.ErrorNotFoundInConfigFile))
	require.Equal(t, f, fNew)

	assert.Equal(t, 1, Entries())
}

func TestPut(t *testing.T) {
	create := mockNewFs(t)

	f, err := mockfs.NewFs(context.Background(), "mock", "/alien", nil)
	require.NoError(t, err)

	assert.Equal(t, 0, Entries())

	Put("mock:/alien", f)

	assert.Equal(t, 1, Entries())

	fNew, err := GetFn(context.Background(), "mock:/alien", create)
	require.NoError(t, err)
	require.Equal(t, f, fNew)

	assert.Equal(t, 1, Entries())

	// Check canonicalisation

	Put("mock:/alien/", f)

	fNew, err = GetFn(context.Background(), "mock:/alien/", create)
	require.NoError(t, err)
	require.Equal(t, f, fNew)

	assert.Equal(t, 1, Entries())
}

func TestPin(t *testing.T) {
	create := mockNewFs(t)

	// Test pinning and unpinning nonexistent
	f, err := mockfs.NewFs(context.Background(), "mock", "/alien", nil)
	require.NoError(t, err)
	Pin(f)
	Unpin(f)

	// Now test pinning an existing
	f2, err := GetFn(context.Background(), "mock:/", create)
	require.NoError(t, err)
	Pin(f2)
	Unpin(f2)
}

func TestPinFile(t *testing.T) {
	defer ClearMappings()
	create := mockNewFs(t)

	// Test pinning and unpinning nonexistent
	f, err := mockfs.NewFs(context.Background(), "mock", "/file.txt", nil)
	require.NoError(t, err)
	Pin(f)
	Unpin(f)

	// Now test pinning an existing
	f2, err := GetFn(context.Background(), "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	assert.Equal(t, 1, len(childParentMap))

	Pin(f2)
	assert.Equal(t, 1, Entries())
	pinned, unpinned := EntriesWithPinCount()
	assert.Equal(t, 0, pinned) // pinning does nothing
	assert.Equal(t, 1, unpinned)

	Unpin(f2)
	assert.Equal(t, 1, Entries())
	pinned, unpinned = EntriesWithPinCount()
	assert.Equal(t, 0, pinned)
	assert.Equal(t, 1, unpinned)

	// try a different child of the same parent, and parent
	// should not add additional cache items
	called = 0 // this one does create() because we haven't seen it before and don't yet know it's a file
	f3, err := GetFn(context.Background(), "mock:/file2.txt", create)
	assert.Equal(t, fs.ErrorIsFile, err)
	assert.Equal(t, 1, Entries())
	assert.Equal(t, 2, len(childParentMap))

	parent, err := GetFn(context.Background(), "mock:/", create)
	assert.NoError(t, err)
	assert.Equal(t, 1, Entries())
	assert.Equal(t, 2, len(childParentMap))

	Pin(f3)
	assert.Equal(t, 1, Entries())
	pinned, unpinned = EntriesWithPinCount()
	assert.Equal(t, 0, pinned) // pinning does nothing
	assert.Equal(t, 1, unpinned)

	Unpin(f3)
	assert.Equal(t, 1, Entries())
	pinned, unpinned = EntriesWithPinCount()
	assert.Equal(t, 0, pinned)
	assert.Equal(t, 1, unpinned)

	Pin(parent)
	assert.Equal(t, 1, Entries())
	pinned, unpinned = EntriesWithPinCount()
	assert.Equal(t, 0, pinned) // pinning does nothing
	assert.Equal(t, 1, unpinned)

	Unpin(parent)
	assert.Equal(t, 1, Entries())
	pinned, unpinned = EntriesWithPinCount()
	assert.Equal(t, 0, pinned)
	assert.Equal(t, 1, unpinned)

	// all 3 should have equal configstrings
	assert.Equal(t, fs.ConfigString(f2), fs.ConfigString(f3))
	assert.Equal(t, fs.ConfigString(f2), fs.ConfigString(parent))
}

func TestClearConfig(t *testing.T) {
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	_, err := GetFn(context.Background(), "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)

	assert.Equal(t, 1, Entries())

	assert.Equal(t, 1, ClearConfig("mock"))

	assert.Equal(t, 0, Entries())
}

func TestClearConfigOverridden(t *testing.T) {
	// A remote opened with overridden config is cached under a
	// name with a {hash} suffix
	create := func(ctx context.Context, path string) (fs.Fs, error) {
		switch path {
		case "mock,potato=true:/":
			return mockfs.NewFs(ctx, "mock{AbCdE}", "/", nil)
		case "mockbackup,potato=true:/":
			return mockfs.NewFs(ctx, "mockbackup{AbCdE}", "/", nil)
		}
		t.Fatalf("Unknown path %q", path)
		panic("unreachable")
	}
	t.Cleanup(Clear)

	for _, path := range []string{"mock,potato=true:/", "mockbackup,potato=true:/"} {
		_, err := GetFn(context.Background(), path, create)
		require.NoError(t, err)
	}
	assert.Equal(t, 2, Entries())
	assert.Equal(t, "mock{AbCdE}:/", Canonicalize("mock,potato=true:/"))
	assert.Equal(t, "mockbackup{AbCdE}:/", Canonicalize("mockbackup,potato=true:/"))

	assert.Equal(t, 1, ClearConfig("mock"))

	assert.Equal(t, 1, Entries())
	assert.Equal(t, "mock,potato=true:/", Canonicalize("mock,potato=true:/"), "mapping not removed")
	assert.Equal(t, "mockbackup{AbCdE}:/", Canonicalize("mockbackup,potato=true:/"), "mapping of another remote removed")
}

func TestClear(t *testing.T) {
	create := mockNewFs(t)

	// Create something
	_, err := GetFn(context.Background(), "mock:/", create)
	require.NoError(t, err)

	assert.Equal(t, 1, Entries())

	Clear()

	assert.Equal(t, 0, Entries())
}

func TestEntries(t *testing.T) {
	create := mockNewFs(t)

	assert.Equal(t, 0, Entries())

	// Create something
	_, err := GetFn(context.Background(), "mock:/", create)
	require.NoError(t, err)

	assert.Equal(t, 1, Entries())
}

// Check changing --fs-cache-expire-duration with options/set takes effect
func TestReloadExpire(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	oldDuration, oldInterval := ci.FsCacheExpireDuration, ci.FsCacheExpireInterval
	defer func() {
		ci.FsCacheExpireDuration, ci.FsCacheExpireInterval = oldDuration, oldInterval
		require.NoError(t, ci.Reload(ctx))
	}()
	create := mockNewFs(t)
	_, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 1, Entries())
	Clear()

	// A duration of 0 stops anything being cached
	ci.FsCacheExpireDuration = 0
	require.NoError(t, ci.Reload(ctx))
	create = mockNewFs(t)
	_, err = GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 0, Entries())

	// and setting it back caches again
	ci.FsCacheExpireDuration = oldDuration
	require.NoError(t, ci.Reload(ctx))
	create = mockNewFs(t)
	_, err = GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 1, Entries())
}

// shutdownFs is a mock backend which counts calls to Shutdown
type shutdownFs struct {
	*mockfs.Fs
	shutdowns int
}

// Shutdown counts the calls
func (f *shutdownFs) Shutdown(ctx context.Context) error {
	f.shutdowns++
	return nil
}

// Check removing a backend from the cache doesn't shut it down, as
// it may still be in use
func TestRemoveDoesNotShutdown(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(Clear)
	var made []*shutdownFs
	create := func(ctx context.Context, path string) (fs.Fs, error) {
		f, err := mockfs.NewFs(ctx, "mock", "/", nil)
		require.NoError(t, err)
		sf := &shutdownFs{Fs: f.(*mockfs.Fs)}
		made = append(made, sf)
		return sf, nil
	}

	_, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 1, ClearConfig("mock"))

	_, err = GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	Clear()

	require.Len(t, made, 2)
	for _, f := range made {
		assert.Equal(t, 0, f.shutdowns)
	}
}

// expireAll removes every backend from the cache as though they had
// all expired
func expireAll() {
	c.DeletePrefix("")
}

// Check a backend made by GetFn's create function is shut down at
// exit, even if it wasn't made by fs.NewFs
func TestGetFnShutdownAtExit(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(Clear)
	var made *shutdownFs
	create := func(ctx context.Context, path string) (fs.Fs, error) {
		f, err := mockfs.NewFs(ctx, "mock", "/", nil)
		require.NoError(t, err)
		made = &shutdownFs{Fs: f.(*mockfs.Fs)}
		return made, nil
	}
	_, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	fs.ShutdownAll(ctx)
	assert.Equal(t, 1, made.shutdowns)
}

// setNoCache sets the expiry duration to 0 for the rest of the test
func setNoCache(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	oldDuration := ci.FsCacheExpireDuration
	t.Cleanup(func() {
		ci.FsCacheExpireDuration = oldDuration
		require.NoError(t, ci.Reload(ctx))
	})
	ci.FsCacheExpireDuration = 0
	require.NoError(t, ci.Reload(ctx))
}

// waitCollected runs the garbage collector until f has been collected
func waitCollected(t *testing.T, f *fs.Fs) {
	collected := make(chan struct{})
	runtime.AddCleanup((*f).(*mockfs.Fs), func(c chan struct{}) { close(c) }, collected)
	*f = nil
	timeout := time.After(10 * time.Second)
	for {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-timeout:
			t.Fatal("backend not garbage collected")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Check a backend which is still in use is returned after it has
// gone from the cache, and a new one is made once it is collected
func TestGetInUse(t *testing.T) {
	ctx := context.Background()
	create := mockNewFs(t)

	f, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	expireAll()
	assert.Equal(t, 0, Entries())

	f2, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Same(t, f, f2)
	assert.Equal(t, 1, called)

	expireAll()
	waitCollected(t, &f)
	called = 0
	_, err = GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 1, called)
}

// Check a backend still in use isn't returned when the expiry
// duration is 0
func TestGetInUseNoCache(t *testing.T) {
	ctx := context.Background()
	setNoCache(t)
	create := mockNewFs(t)

	f, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	called = 0
	f2, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.NotSame(t, f, f2)
	assert.Equal(t, 1, called)
}

// Check a file's parent which is still in use is returned after it
// has gone from the cache
func TestGetInUseFile(t *testing.T) {
	defer ClearMappings()
	ctx := context.Background()
	create := mockNewFs(t)

	f, err := GetFn(ctx, "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)

	expireAll()
	f2, err := GetFn(ctx, "mock:/file.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	assert.Same(t, f, f2)

	expireAll()
	f2, err = GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Same(t, f, f2)

	// A new name for the parent finds it too
	expireAll()
	called = 0
	f2, err = GetFn(ctx, "mock:/file2.txt", create)
	require.Equal(t, fs.ErrorIsFile, err)
	assert.Same(t, f, f2)
	assert.Equal(t, 1, called)
}

// Check ClearConfig and Clear stop a backend in use being returned
func TestClearInUse(t *testing.T) {
	ctx := context.Background()
	create := mockNewFs(t)

	f, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.Equal(t, 1, ClearConfig("mock"))
	called = 0
	f2, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.NotSame(t, f, f2)

	Clear()
	called = 0
	f3, err := GetFn(ctx, "mock:/", create)
	require.NoError(t, err)
	assert.NotSame(t, f2, f3)
}
