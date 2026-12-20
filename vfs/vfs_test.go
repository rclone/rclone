// Test suite for vfs

package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Some times used in the tests
var (
	t1 = fstest.Time("2001-02-03T04:05:06.499999999Z")
	t2 = fstest.Time("2011-12-25T12:59:59.123456789Z")
	t3 = fstest.Time("2011-12-30T12:59:59.000000000Z")
)

// Constants uses in the tests
const (
	writeBackDelay      = fs.Duration(100 * time.Millisecond) // A short writeback delay for testing
	waitForWritersDelay = 30 * time.Second                    // time to wait for existing writers
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

// Clean up a test VFS
func cleanupVFS(t *testing.T, vfs *VFS) {
	vfs.WaitForWriters(waitForWritersDelay)
	err := vfs.CleanUp()
	require.NoError(t, err)
	vfs.Shutdown()
}

// Create a new VFS
func newTestVFSOpt(t *testing.T, opt *vfscommon.Options) (r *fstest.Run, vfs *VFS) {
	r = fstest.NewRun(t)
	vfs = New(context.Background(), r.Fremote, opt)
	t.Cleanup(func() {
		cleanupVFS(t, vfs)
	})
	return r, vfs
}

// Create a new VFS with default options
func newTestVFS(t *testing.T) (r *fstest.Run, vfs *VFS) {
	return newTestVFSOpt(t, nil)
}

// Check baseHandle performs as advertised
func TestVFSbaseHandle(t *testing.T) {
	fh := baseHandle{}

	err := fh.Chdir()
	assert.Equal(t, ENOSYS, err)

	err = fh.Chmod(0)
	assert.Equal(t, ENOSYS, err)

	err = fh.Chown(0, 0)
	assert.Equal(t, ENOSYS, err)

	err = fh.Close()
	assert.Equal(t, ENOSYS, err)

	fd := fh.Fd()
	assert.Equal(t, uintptr(0), fd)

	name := fh.Name()
	assert.Equal(t, "", name)

	_, err = fh.Read(nil)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.ReadAt(nil, 0)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.Readdir(0)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.Readdirnames(0)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.Seek(0, io.SeekStart)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.Stat()
	assert.Equal(t, ENOSYS, err)

	err = fh.Sync()
	assert.Equal(t, nil, err)

	err = fh.Truncate(0)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.Write(nil)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.WriteAt(nil, 0)
	assert.Equal(t, ENOSYS, err)

	_, err = fh.WriteString("")
	assert.Equal(t, ENOSYS, err)

	err = fh.Flush()
	assert.Equal(t, ENOSYS, err)

	err = fh.Release()
	assert.Equal(t, ENOSYS, err)

	node := fh.Node()
	assert.Nil(t, node)
}

// TestVFSNew sees if the New command works properly
func TestVFSNew(t *testing.T) {
	// Check active cache has this many entries
	checkActiveCacheEntries := func(i int) {
		_, count := activeCacheEntries()
		assert.Equal(t, i, count)
	}

	checkActiveCacheEntries(0)

	r, vfs := newTestVFS(t)

	// Check making a VFS with nil options
	var defaultOpt = vfscommon.Opt
	defaultOpt.Init(context.Background())

	checkActiveCacheEntries(1)

	// Check that we get the same VFS if we ask for it again with
	// the same options
	vfs2 := New(context.Background(), r.Fremote, nil)
	assert.Equal(t, fmt.Sprintf("%p", vfs), fmt.Sprintf("%p", vfs2))

	checkActiveCacheEntries(1)

	// Shut the new VFS down and check the cache still has stuff in
	vfs2.Shutdown()

	checkActiveCacheEntries(1)

	cleanupVFS(t, vfs)

	checkActiveCacheEntries(0)
}

// TestVFSHold checks a held VFS isn't shut down until it is released
// and can't be held once shut down.
func TestVFSHold(t *testing.T) {
	r := fstest.NewRun(t)
	vfs := New(context.Background(), r.Fremote, nil)

	require.True(t, vfs.Hold())
	vfs.Shutdown()
	assert.NoError(t, vfs.ctx.Err(), "VFS shut down while held")

	vfs.Shutdown()
	assert.Error(t, vfs.ctx.Err(), "VFS not shut down when released")
	assert.False(t, vfs.Hold(), "VFS held after being shut down")
}

// TestVFSNewShuttingDown checks New doesn't reuse a VFS which is being
// shut down but hasn't yet removed itself from the active cache.
func TestVFSNewShuttingDown(t *testing.T) {
	r := fstest.NewRun(t)
	vfs := New(context.Background(), r.Fremote, nil)

	// The state Shutdown leaves the VFS in while it waits for activeMu
	vfs.inUse.Store(0)
	vfs2 := New(context.Background(), r.Fremote, nil)
	assert.NotSame(t, vfs, vfs2, "reused a VFS being shut down")
	assert.Equal(t, int32(0), vfs.inUse.Load())

	vfs.Shutdown()
	vfs2.Shutdown()
}

// TestVFSBusy checks Busy reports files open for write and cached
// files which haven't been uploaded yet.
func TestVFSBusy(t *testing.T) {
	opt := vfscommon.Opt
	opt.CacheMode = vfscommon.CacheModeWrites
	opt.WriteBack = 10 * writeBackDelay
	_, vfs := newTestVFSOpt(t, &opt)
	assert.False(t, vfs.Busy())

	fh, err := vfs.Create("file.txt")
	require.NoError(t, err)
	assert.True(t, vfs.Busy(), "not busy with a file open for write")

	_, err = fh.WriteString("hello")
	require.NoError(t, err)
	require.NoError(t, fh.Close())
	assert.True(t, vfs.Busy(), "not busy with a file waiting to be uploaded")

	vfs.WaitForWriters(waitForWritersDelay)
	assert.False(t, vfs.Busy(), "busy after the file was uploaded")
}

// TestVFSNewWithOpts sees if the New command works properly
func TestVFSNewWithOpts(t *testing.T) {
	var opt = vfscommon.Opt
	opt.DirPerms = 0777
	opt.FilePerms = 0666
	opt.Umask = 0002
	_, vfs := newTestVFSOpt(t, &opt)

	assert.Equal(t, vfscommon.FileMode(0775)|vfscommon.FileMode(os.ModeDir), vfs.Opt.DirPerms)
	assert.Equal(t, vfscommon.FileMode(0664), vfs.Opt.FilePerms)
}

// TestVFSRoot checks root directory is present and correct
func TestVFSRoot(t *testing.T) {
	_, vfs := newTestVFS(t)

	root, err := vfs.Root()
	require.NoError(t, err)
	assert.Equal(t, vfs.root, root)
	assert.True(t, root.IsDir())
	assert.Equal(t, os.FileMode(vfs.Opt.DirPerms).Perm(), root.Mode().Perm())
}

func TestVFSStat(t *testing.T) {
	r, vfs := newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "file1", "file1 contents", t1)
	file2 := r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)
	r.CheckRemoteItems(t, file1, file2)

	node, err := vfs.Stat("file1")
	require.NoError(t, err)
	assert.True(t, node.IsFile())
	assert.Equal(t, "file1", node.Name())

	node, err = vfs.Stat("dir")
	require.NoError(t, err)
	assert.True(t, node.IsDir())
	assert.Equal(t, "dir", node.Name())

	node, err = vfs.Stat("dir/file2")
	require.NoError(t, err)
	assert.True(t, node.IsFile())
	assert.Equal(t, "file2", node.Name())

	_, err = vfs.Stat("not found")
	assert.Equal(t, os.ErrNotExist, err)

	_, err = vfs.Stat("dir/not found")
	assert.Equal(t, os.ErrNotExist, err)

	_, err = vfs.Stat("not found/not found")
	assert.Equal(t, os.ErrNotExist, err)

	_, err = vfs.Stat("file1/under a file")
	assert.Equal(t, os.ErrNotExist, err)
}

func TestVFSStatParent(t *testing.T) {
	r, vfs := newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "file1", "file1 contents", t1)
	file2 := r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)
	r.CheckRemoteItems(t, file1, file2)

	node, leaf, err := vfs.StatParent("file1")
	require.NoError(t, err)
	assert.True(t, node.IsDir())
	assert.Equal(t, "/", node.Name())
	assert.Equal(t, "file1", leaf)

	node, leaf, err = vfs.StatParent("dir/file2")
	require.NoError(t, err)
	assert.True(t, node.IsDir())
	assert.Equal(t, "dir", node.Name())
	assert.Equal(t, "file2", leaf)

	node, leaf, err = vfs.StatParent("not found")
	require.NoError(t, err)
	assert.True(t, node.IsDir())
	assert.Equal(t, "/", node.Name())
	assert.Equal(t, "not found", leaf)

	_, _, err = vfs.StatParent("not found dir/not found")
	assert.Equal(t, os.ErrNotExist, err)

	_, _, err = vfs.StatParent("file1/under a file")
	assert.Equal(t, os.ErrExist, err)
}

func TestVFSAddVirtual(t *testing.T) {
	_, vfs := newTestVFS(t)

	require.NoError(t, vfs.AddVirtual("file", 17, false))
	node, err := vfs.Stat("file")
	require.NoError(t, err)
	assert.True(t, node.IsFile())
	assert.Equal(t, int64(17), node.Size())

	require.NoError(t, vfs.AddVirtual("dir/", 0, true))
	node, err = vfs.Stat("dir")
	require.NoError(t, err)
	assert.True(t, node.IsDir())

	require.NoError(t, vfs.AddVirtual("dir/file2", 18, false))
	node, err = vfs.Stat("dir/file2")
	require.NoError(t, err)
	assert.True(t, node.IsFile())
	assert.Equal(t, int64(18), node.Size())
}

func TestVFSOpenFile(t *testing.T) {
	r, vfs := newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "file1", "file1 contents", t1)
	file2 := r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)
	r.CheckRemoteItems(t, file1, file2)

	fd, err := vfs.OpenFile("file1", os.O_RDONLY, 0777)
	require.NoError(t, err)
	assert.NotNil(t, fd)
	require.NoError(t, fd.Close())

	fd, err = vfs.OpenFile("dir", os.O_RDONLY, 0777)
	require.NoError(t, err)
	assert.NotNil(t, fd)
	require.NoError(t, fd.Close())

	fd, err = vfs.OpenFile("dir/new_file.txt", os.O_RDONLY, 0777)
	assert.Equal(t, os.ErrNotExist, err)
	assert.Nil(t, fd)

	fd, err = vfs.OpenFile("dir/new_file.txt", os.O_WRONLY|os.O_CREATE, 0777)
	require.NoError(t, err)
	assert.NotNil(t, fd)
	err = fd.Close()
	if !errors.Is(err, fs.ErrorCantUploadEmptyFiles) {
		require.NoError(t, err)
	}

	fd, err = vfs.OpenFile("not found/new_file.txt", os.O_WRONLY|os.O_CREATE, 0777)
	assert.Equal(t, os.ErrNotExist, err)
	assert.Nil(t, fd)
}

func TestVFSRename(t *testing.T) {
	r, vfs := newTestVFS(t)

	features := r.Fremote.Features()
	if features.Move == nil && features.Copy == nil {
		t.Skip("skip as can't rename files")
	}

	file1 := r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)
	r.CheckRemoteItems(t, file1)

	err := vfs.Rename("dir/file2", "dir/file1")
	require.NoError(t, err)
	file1.Path = "dir/file1"
	r.CheckRemoteItems(t, file1)

	err = vfs.Rename("dir/file1", "file0")
	require.NoError(t, err)
	file1.Path = "file0"
	r.CheckRemoteItems(t, file1)

	err = vfs.Rename("not found/file0", "file0")
	assert.Equal(t, os.ErrNotExist, err)

	err = vfs.Rename("file0", "not found/file0")
	assert.Equal(t, os.ErrNotExist, err)
}

func TestVFSStatfs(t *testing.T) {
	r, vfs := newTestVFS(t)

	// pre-conditions
	assert.Nil(t, vfs.usage)
	assert.True(t, vfs.usageTime.IsZero())

	aboutSupported := r.Fremote.Features().About != nil

	// read
	total, used, free := vfs.Statfs()
	if !aboutSupported {
		assert.Equal(t, int64(unknownFreeBytes), total)
		assert.Equal(t, int64(unknownFreeBytes), free)
		assert.Equal(t, int64(0), used)
		return // can't test anything else if About not supported
	}
	require.NotNil(t, vfs.usage)
	assert.False(t, vfs.usageTime.IsZero())
	if vfs.usage.Total != nil {
		assert.Equal(t, *vfs.usage.Total, total)
	} else {
		assert.True(t, total >= int64(unknownFreeBytes))
	}
	if vfs.usage.Free != nil {
		assert.Equal(t, *vfs.usage.Free, free)
	} else {
		if vfs.usage.Total != nil && vfs.usage.Used != nil {
			assert.Equal(t, free, total-used)
		} else {
			assert.True(t, free >= int64(unknownFreeBytes))
		}
	}
	if vfs.usage.Used != nil {
		assert.Equal(t, *vfs.usage.Used, used)
	} else {
		assert.Equal(t, int64(0), used)
	}

	// read cached
	oldUsage := vfs.usage
	oldTime := vfs.usageTime
	total2, used2, free2 := vfs.Statfs()
	assert.Equal(t, oldUsage, vfs.usage)
	assert.Equal(t, total, total2)
	assert.Equal(t, used, used2)
	assert.Equal(t, free, free2)
	assert.Equal(t, oldTime, vfs.usageTime)
}

// newStatfsTestVFS returns a mockfs with a controllable About and a VFS using
// a one hour DirCacheTime.
func newStatfsTestVFS(t *testing.T, usedIsSize bool) (*mockfs.Fs, *VFS) {
	t.Helper()
	ctx := context.Background()
	f, err := mockfs.NewFs(ctx, "mock", "root", nil)
	require.NoError(t, err)
	mock := f.(*mockfs.Fs)
	opt := vfscommon.Opt
	opt.DirCacheTime = fs.Duration(time.Hour)
	opt.UsedIsSize = usedIsSize
	vfs := New(ctx, mock, &opt)
	t.Cleanup(func() { vfs.Shutdown() })
	return mock, vfs
}

func statfsUsage(total, used, free int64) *fs.Usage {
	return &fs.Usage{
		Total: fs.NewUsageValue(total),
		Used:  fs.NewUsageValue(used),
		Free:  fs.NewUsageValue(free),
	}
}

func statfsResult(vfs *VFS) [3]int64 {
	total, used, free := vfs.Statfs()
	return [3]int64{total, used, free}
}

type failingListFs struct {
	*mockfs.Fs
	fail atomic.Bool
}

var _ fs.Fs = (*failingListFs)(nil)

func (f *failingListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if f.fail.Load() {
		return nil, errors.New("list failed")
	}
	return f.Fs.List(ctx, dir)
}

func TestVFSStatfsAboutError(t *testing.T) {
	fallback := [3]int64{unknownFreeBytes, 0, unknownFreeBytes}

	t.Run("cold cache falls back and retries after backoff", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, false)
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("about failed")
			}
			return statfsUsage(100, 40, 60), nil
		}

		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)

		// The failure is not retried inside the backoff.
		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)

		vfs.usageErrTime = time.Now().Add(-2 * time.Minute)
		assert.Equal(t, [3]int64{100, 40, 60}, statfsResult(vfs))
		assert.Equal(t, 2, calls)
		assert.True(t, vfs.usageErrTime.IsZero())
	})

	t.Run("warm cache keeps previous usage", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, false)
		var aboutErr error
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			if aboutErr != nil {
				return nil, aboutErr
			}
			if calls == 3 {
				return statfsUsage(200, 80, 120), nil
			}
			return statfsUsage(100, 40, 60), nil
		}

		assert.Equal(t, [3]int64{100, 40, 60}, statfsResult(vfs))
		aboutErr = errors.New("about failed")
		vfs.usageTime = time.Now().Add(-2 * time.Hour)
		assert.Equal(t, [3]int64{100, 40, 60}, statfsResult(vfs))
		assert.Equal(t, 2, calls)

		vfs.usageErrTime = time.Now().Add(-2 * time.Minute)
		aboutErr = nil
		assert.Equal(t, [3]int64{200, 80, 120}, statfsResult(vfs))
		assert.Equal(t, 3, calls)
	})

	t.Run("usedIsSize skips walk on About error", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		mock.AddObject(mockobject.New("file.txt").WithContent([]byte("hello world"), mockobject.SeekModeNone))
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			return nil, errors.New("about failed")
		}

		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)
		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)
	})

	t.Run("nil usage is an error", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			return nil, nil
		}

		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)
	})

	t.Run("walk error keeps previous usage", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		mock.AddObject(mockobject.New("file.txt").WithContent([]byte("hello world"), mockobject.SeekModeNone))
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			if calls == 1 {
				return statfsUsage(100, 40, 60), nil
			}
			return statfsUsage(200, 80, 120), nil
		}
		wrapped := &failingListFs{Fs: mock}
		vfs.f = wrapped

		assert.Equal(t, [3]int64{100, 11, 89}, statfsResult(vfs))
		wrapped.fail.Store(true)
		vfs.usageTime = time.Now().Add(-2 * time.Hour)
		assert.Equal(t, [3]int64{100, 11, 89}, statfsResult(vfs))
		assert.Equal(t, 2, calls)

		// The failed walk is not retried inside the backoff.
		assert.Equal(t, [3]int64{100, 11, 89}, statfsResult(vfs))
		assert.Equal(t, 2, calls)

		vfs.usageErrTime = time.Now().Add(-2 * time.Minute)
		wrapped.fail.Store(false)
		assert.Equal(t, [3]int64{200, 11, 189}, statfsResult(vfs))
		assert.Equal(t, 3, calls)
	})

	t.Run("panic propagates and clears the refresh latch", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, false)
		calls := 0
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			calls++
			if calls == 1 {
				panic("about panicked")
			}
			return statfsUsage(100, 40, 60), nil
		}

		assert.PanicsWithValue(t, "about panicked", func() { vfs.Statfs() })
		assert.False(t, vfs.usageRefreshing)
		assert.False(t, vfs.usageErrTime.IsZero())
		assert.Equal(t, 1, calls)

		assert.Equal(t, fallback, statfsResult(vfs))
		assert.Equal(t, 1, calls)

		vfs.usageErrTime = time.Now().Add(-2 * time.Minute)
		assert.Equal(t, [3]int64{100, 40, 60}, statfsResult(vfs))
		assert.Equal(t, 2, calls)
	})
}

func TestVFSStatfsUsedIsSize(t *testing.T) {
	t.Run("about usage is copied and not mutated", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		mock.AddObject(mockobject.New("file.txt").WithContent([]byte("hello world"), mockobject.SeekModeNone))
		about := statfsUsage(100, 40, 60)
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			return about, nil
		}

		assert.Equal(t, [3]int64{100, 11, 89}, statfsResult(vfs))
		assert.Equal(t, int64(100), *about.Total)
		assert.Equal(t, int64(40), *about.Used)
		assert.Equal(t, int64(60), *about.Free)
	})

	t.Run("about without total keeps free", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		mock.AddObject(mockobject.New("file.txt").WithContent([]byte("hello world"), mockobject.SeekModeNone))
		mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
			return &fs.Usage{
				Used: fs.NewUsageValue(int64(40)),
				Free: fs.NewUsageValue(int64(60)),
			}, nil
		}

		assert.Equal(t, [3]int64{71, 11, 60}, statfsResult(vfs))
	})

	t.Run("no about", func(t *testing.T) {
		mock, vfs := newStatfsTestVFS(t, true)
		mock.AddObject(mockobject.New("file.txt").WithContent([]byte("hello world"), mockobject.SeekModeNone))
		mock.Features().About = nil

		assert.Equal(t, [3]int64{unknownFreeBytes + 11, 11, unknownFreeBytes}, statfsResult(vfs))
	})
}

func TestVFSStatfsConcurrentRefresh(t *testing.T) {
	mock, vfs := newStatfsTestVFS(t, false)
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var calls atomic.Int32
	mock.Features().About = func(ctx context.Context) (*fs.Usage, error) {
		if calls.Add(1) == 1 {
			return statfsUsage(100, 40, 60), nil
		}
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return statfsUsage(200, 80, 120), nil
	}

	assert.Equal(t, [3]int64{100, 40, 60}, statfsResult(vfs))
	assert.Equal(t, int32(1), calls.Load())

	// Make the cache stale and start a refresh which blocks in About.
	vfs.usageTime = time.Now().Add(-2 * time.Hour)
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		vfs.Statfs()
	}()
	<-started

	// A concurrent Statfs returns the previous usage without calling About.
	result := make(chan [3]int64, 1)
	go func() { result <- statfsResult(vfs) }()
	select {
	case got := <-result:
		assert.Equal(t, [3]int64{100, 40, 60}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("Statfs blocked on a refresh in progress")
	}
	assert.Equal(t, int32(2), calls.Load())

	unblock()
	<-refreshDone
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, [3]int64{200, 80, 120}, statfsResult(vfs))
}

func TestVFSMkdir(t *testing.T) {
	r, vfs := newTestVFS(t)

	if !r.Fremote.Features().CanHaveEmptyDirectories {
		return // can't test if can't have empty directories
	}

	r.CheckRemoteListing(t, nil, []string{})

	// Try making the root
	err := vfs.Mkdir("", 0777)
	require.NoError(t, err)
	r.CheckRemoteListing(t, nil, []string{})

	// Try making a sub directory
	err = vfs.Mkdir("a", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a"})

	// Try making an existing directory
	err = vfs.Mkdir("a", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a"})

	// Try making a new directory
	err = vfs.Mkdir("b/", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "b"})

	// Try making a new directory
	err = vfs.Mkdir("/c", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "b", "c"})

	// Try making a new directory
	err = vfs.Mkdir("/d/", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "b", "c", "d"})

	vfs.Opt.ReadOnly = true
	err = vfs.Mkdir("", 0777)
	assert.Equal(t, EROFS, err)
	err = vfs.Mkdir("e", 0777)
	assert.Equal(t, EROFS, err)
}

func TestVFSMkdirAll(t *testing.T) {
	r, vfs := newTestVFS(t)

	if !r.Fremote.Features().CanHaveEmptyDirectories {
		return // can't test if can't have empty directories
	}

	r.CheckRemoteListing(t, nil, []string{})

	// Try making the root
	err := vfs.MkdirAll("", 0777)
	require.NoError(t, err)
	r.CheckRemoteListing(t, nil, []string{})

	// Try making a sub directory
	err = vfs.MkdirAll("a/b/c/d", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "a/b", "a/b/c", "a/b/c/d"})

	// Try making an existing directory
	err = vfs.MkdirAll("a/b/c", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "a/b", "a/b/c", "a/b/c/d"})

	// Try making an existing directory
	err = vfs.MkdirAll("/a/b/c/", 0777)
	require.NoError(t, err)

	r.CheckRemoteListing(t, nil, []string{"a", "a/b", "a/b/c", "a/b/c/d"})
}

func TestFillInMissingSizes(t *testing.T) {
	const unknownFree = 10
	for _, test := range []struct {
		total, free, used             int64
		wantTotal, wantUsed, wantFree int64
	}{
		{
			total: 20, free: 5, used: 15,
			wantTotal: 20, wantFree: 5, wantUsed: 15,
		},
		{
			total: 20, free: 5, used: -1,
			wantTotal: 20, wantFree: 5, wantUsed: 15,
		},
		{
			total: 20, free: -1, used: 15,
			wantTotal: 20, wantFree: 5, wantUsed: 15,
		},
		{
			total: 20, free: -1, used: 25,
			wantTotal: 20, wantFree: 0, wantUsed: 25,
		},
		{
			total: 20, free: -1, used: -1,
			wantTotal: 20, wantFree: 20, wantUsed: 0,
		},
		{
			total: -1, free: 5, used: 15,
			wantTotal: 20, wantFree: 5, wantUsed: 15,
		},
		{
			total: -1, free: 15, used: -1,
			wantTotal: 15, wantFree: 15, wantUsed: 0,
		},
		{
			total: -1, free: -1, used: 15,
			wantTotal: 25, wantFree: 10, wantUsed: 15,
		},
		{
			total: -1, free: -1, used: -1,
			wantTotal: 10, wantFree: 10, wantUsed: 0,
		},
	} {
		t.Run(fmt.Sprintf("total=%d,free=%d,used=%d", test.total, test.free, test.used), func(t *testing.T) {
			gotTotal, gotUsed, gotFree := fillInMissingSizes(test.total, test.used, test.free, unknownFree)
			assert.Equal(t, test.wantTotal, gotTotal, "total")
			assert.Equal(t, test.wantUsed, gotUsed, "used")
			assert.Equal(t, test.wantFree, gotFree, "free")
		})
	}
}

func TestVFSIsMetadataFile(t *testing.T) {
	_, vfs := newTestVFS(t)

	rawName, found := vfs.isMetadataFile("leaf.metadata")
	assert.Equal(t, "leaf.metadata", rawName)
	assert.Equal(t, false, found)

	vfs.Opt.MetadataExtension = ".metadata"

	rawName, found = vfs.isMetadataFile("leaf.metadata")
	assert.Equal(t, "leaf", rawName)
	assert.Equal(t, true, found)
}

// Check CreateSymlink reports a failure to write the link
func TestVFSCreateSymlinkError(t *testing.T) {
	ctx := context.Background()
	f, err := mockfs.NewFs(ctx, "mock", "root", nil)
	require.NoError(t, err)
	opt := vfscommon.Opt
	opt.Links = true
	vfs := New(ctx, f, &opt)
	defer vfs.Shutdown()

	_, err = vfs.CreateSymlink("target", "link")
	require.ErrorIs(t, err, mockfs.ErrNotImplemented)
	_, err = vfs.Stat("link")
	assert.ErrorIs(t, err, ENOENT)
}
