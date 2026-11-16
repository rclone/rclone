package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dirCreate(t *testing.T) (r *fstest.Run, vfs *VFS, dir *Dir, item fstest.Item) {
	r, vfs = newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	r.CheckRemoteItems(t, file1)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	require.True(t, node.IsDir())

	return r, vfs, node.(*Dir), file1
}

// TestDirLinksInvalidName checks that with --links an object called
// "...rclonelink" doesn't become a directory entry called "..", which
// would address the parent, whether it comes from a listing or from
// the cache.
func TestDirLinksInvalidName(t *testing.T) {
	opt := vfscommon.Opt
	opt.Links = true
	r, vfs := newTestVFSOpt(t, &opt)

	file1 := r.WriteObject(context.Background(), "dir/.."+fs.LinkSuffix, "target", t1)
	file2 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	r.CheckRemoteItems(t, file1, file2)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)

	checkEntries := func() {
		t.Helper()
		entries, err := dir.ReadDirAll()
		require.NoError(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		assert.Equal(t, []string{"file1"}, names)
	}
	checkEntries()

	for _, leaf := range []string{".." + fs.LinkSuffix, "." + fs.LinkSuffix, fs.LinkSuffix} {
		dir.AddVirtual(leaf, 6, false)
	}
	checkEntries()
}

func TestDirMethods(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	// String
	assert.Equal(t, "dir/", dir.String())
	assert.Equal(t, "<nil *Dir>", (*Dir)(nil).String())

	// IsDir
	assert.Equal(t, true, dir.IsDir())

	// IsFile
	assert.Equal(t, false, dir.IsFile())

	// Mode
	assert.Equal(t, os.FileMode(vfs.Opt.DirPerms), dir.Mode())

	// Name
	assert.Equal(t, "dir", dir.Name())

	// Path
	assert.Equal(t, "dir", dir.Path())

	// Sys
	assert.Equal(t, nil, dir.Sys())

	// SetSys
	dir.SetSys(42)
	assert.Equal(t, 42, dir.Sys())

	// Inode
	assert.NotEqual(t, uint64(0), dir.Inode())

	// Node
	assert.Equal(t, dir, dir.Node())

	// ModTime
	assert.WithinDuration(t, t1, dir.ModTime(), 100*365*24*60*60*time.Second)

	// Size
	assert.Equal(t, int64(0), dir.Size())

	// Sync
	assert.NoError(t, dir.Sync())

	// DirEntry
	assert.Equal(t, dir.entry, dir.DirEntry())

	// VFS
	assert.Equal(t, vfs, dir.VFS())
}

func TestDirForgetAll(t *testing.T) {
	_, vfs, dir, file1 := dirCreate(t)

	// Make sure / and dir are in cache
	_, err := vfs.Stat(file1.Path)
	require.NoError(t, err)

	root, err := vfs.Root()
	require.NoError(t, err)

	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 1, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.False(t, dir.read.IsZero())

	dir.ForgetAll()
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	root.ForgetAll()
	assert.Equal(t, 0, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.True(t, root.read.IsZero())
}

func TestDirForgetPath(t *testing.T) {
	_, vfs, dir, file1 := dirCreate(t)

	// Make sure / and dir are in cache
	_, err := vfs.Stat(file1.Path)
	require.NoError(t, err)

	root, err := vfs.Root()
	require.NoError(t, err)

	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 1, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.False(t, dir.read.IsZero())

	root.ForgetPath("dir/notfound", fs.EntryObject)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 1, len(dir.items))
	assert.False(t, root.read.IsZero())
	assert.True(t, dir.read.IsZero())

	root.ForgetPath("dir", fs.EntryDirectory)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
	assert.True(t, root.read.IsZero())

	root.ForgetPath("not/in/cache", fs.EntryDirectory)
	assert.Equal(t, 1, len(root.items))
	assert.Equal(t, 0, len(dir.items))
}

func TestDirWalk(t *testing.T) {
	r, vfs, _, file1 := dirCreate(t)

	file2 := r.WriteObject(context.Background(), "fil/a/b/c", "super long file", t1)
	r.CheckRemoteItems(t, file1, file2)

	root, err := vfs.Root()
	require.NoError(t, err)

	// Forget the cache since we put another object in
	root.ForgetAll()

	// Read the directories in
	_, err = vfs.Stat("dir")
	require.NoError(t, err)
	_, err = vfs.Stat("fil/a/b")
	require.NoError(t, err)
	fil, err := vfs.Stat("fil")
	require.NoError(t, err)

	var result []string
	fn := func(d *Dir) {
		result = append(result, d.path)
	}

	result = nil
	root.walk(fn)
	sort.Strings(result) // sort as there is a map traversal involved
	assert.Equal(t, []string{"", "dir", "fil", "fil/a", "fil/a/b"}, result)

	assert.Nil(t, root.cachedDir("not found"))
	if dir := root.cachedDir("dir"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"dir"}, result)
	}
	if dir := root.cachedDir("fil"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a", "fil"}, result)
	}
	if dir := fil.(*Dir); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a", "fil"}, result)
	}
	if dir := root.cachedDir("fil/a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := fil.(*Dir).cachedDir("a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := root.cachedDir("fil/a"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b", "fil/a"}, result)
	}
	if dir := root.cachedDir("fil/a/b"); assert.NotNil(t, dir) {
		result = nil
		dir.walk(fn)
		assert.Equal(t, []string{"fil/a/b"}, result)
	}
}

func TestDirSetModTime(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	err := dir.SetModTime(t1)
	require.NoError(t, err)
	assert.WithinDuration(t, t1, dir.ModTime(), time.Second)

	err = dir.SetModTime(t2)
	require.NoError(t, err)
	assert.WithinDuration(t, t2, dir.ModTime(), time.Second)

	vfs.Opt.ReadOnly = true
	err = dir.SetModTime(t2)
	assert.Equal(t, EROFS, err)
}

func TestDirStat(t *testing.T) {
	_, _, dir, _ := dirCreate(t)

	node, err := dir.Stat("file1")
	require.NoError(t, err)
	_, ok := node.(*File)
	assert.True(t, ok)
	assert.Equal(t, int64(14), node.Size())
	assert.Equal(t, "file1", node.Name())

	_, err = dir.Stat("not found")
	assert.Equal(t, ENOENT, err)
}

// This lists dir and checks the listing is as expected
func checkListing(t *testing.T, dir *Dir, want []string) {
	var got []string
	nodes, err := dir.ReadDirAll()
	require.NoError(t, err)
	for _, node := range nodes {
		got = append(got, fmt.Sprintf("%s,%d,%v", node.Name(), node.Size(), node.IsDir()))
	}
	assert.Equal(t, want, got)
}

// blockedListingFs wraps an Fs and blocks one directory listing until released.
type blockedListingFs struct {
	fs.Fs
	slowDir     string
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
	listMu      sync.Mutex
	listCount   int
}

func newBlockedListingFs(base fs.Fs, slowDir string) *blockedListingFs {
	return &blockedListingFs{
		Fs:      base,
		slowDir: slowDir,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

// Name distinguishes the wrapper from the underlying Fs for VFS cache tests.
func (f *blockedListingFs) Name() string { return f.Fs.Name() + "-blocked-listing" }

// List blocks the configured directory until releaseListing is called.
func (f *blockedListingFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if dir == f.slowDir {
		f.listMu.Lock()
		f.listCount++
		f.listMu.Unlock()
	}
	entries, err := f.Fs.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	if dir == f.slowDir {
		f.startedOnce.Do(func() { close(f.started) })
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return entries, nil
}

func (f *blockedListingFs) listings() int {
	f.listMu.Lock()
	defer f.listMu.Unlock()
	return f.listCount
}

func (f *blockedListingFs) releaseListing() {
	f.releaseOnce.Do(func() { close(f.release) })
}

func setupBlockedListing(t *testing.T, base fs.Fs) (*VFS, *blockedListingFs, *Dir, *Dir) {
	t.Helper()
	f := newBlockedListingFs(base, "parent/slow")
	opt := vfscommon.Opt
	opt.DirCacheTime = fs.Duration(time.Hour)
	opt.PollInterval = 0
	vfs := New(context.Background(), f, &opt)
	t.Cleanup(func() {
		f.releaseListing()
		vfs.Shutdown()
	})

	node, err := vfs.Stat("parent")
	require.NoError(t, err)
	parent := node.(*Dir)
	_, err = parent.ReadDirAll()
	require.NoError(t, err)
	node, err = vfs.Stat("parent/slow")
	require.NoError(t, err)
	slow := node.(*Dir)
	return vfs, f, parent, slow
}

func startBlockedListing(t *testing.T, f *blockedListingFs, slow *Dir) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := slow.ReadDirAll()
		done <- err
	}()
	select {
	case <-f.started:
	case <-time.After(time.Second):
		t.Fatal("slow listing did not start")
	}
	return done
}

func waitForListing(t *testing.T, f *blockedListingFs, done <-chan error) {
	t.Helper()
	f.releaseListing()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("slow listing did not finish after release")
	}
}

func TestDirAddObjectDuringListing(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("requires the local test filesystem")
	}
	r := fstest.NewRun(t)
	r.WriteObject(context.Background(), "parent/slow/during", "old", t1)
	_, f, _, slow := setupBlockedListing(t, r.Fremote)
	done := startBlockedListing(t, f, slow)

	r.WriteObject(context.Background(), "parent/slow/during", "new content", t1.Add(time.Second))
	obj, err := r.Fremote.NewObject(context.Background(), "parent/slow/during")
	require.NoError(t, err)
	added := newFile(slow, slow.Path(), obj, "during")
	slow.addObject(added)

	waitForListing(t, f, done)
	assert.Equal(t, 1, f.listings(), "the raced listing should commit without a retry")
	nodes, err := slow.ReadDirAll()
	require.NoError(t, err)
	assert.Len(t, nodes, 1)
	slow.mu.RLock()
	got := slow.items["during"]
	slow.mu.RUnlock()
	require.Same(t, added, got, "the stale listing must not replace the newer object")
	assert.Equal(t, int64(len("new content")), got.Size())
}

func TestDirCleanupDuringListingWithVirtualEntries(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("requires the local test filesystem")
	}
	r := fstest.NewRun(t)
	r.WriteObject(context.Background(), "parent/slow/during", "old", t1)
	_, f, _, slow := setupBlockedListing(t, r.Fremote)
	slow.addObject(newFile(slow, slow.Path(), nil, "uploading"))
	done := startBlockedListing(t, f, slow)

	r.WriteObject(context.Background(), "parent/slow/during", "new content", t1.Add(time.Second))
	obj, err := r.Fremote.NewObject(context.Background(), "parent/slow/during")
	require.NoError(t, err)
	added := newFile(slow, slow.Path(), obj, "during")
	slow.addObject(added)

	// Exercise the callback used by the cleanup timer without waiting for it.
	slow.cacheCleanup()
	waitForListing(t, f, done)
	assert.Equal(t, 1, f.listings(), "cleanup with retained virtual entries must not discard the listing")
	nodes, err := slow.ReadDirAll()
	require.NoError(t, err)
	assert.Len(t, nodes, 2)
	slow.mu.RLock()
	got := slow.items["during"]
	_, found := slow.items["uploading"]
	slow.mu.RUnlock()
	require.Same(t, added, got, "the stale listing must not replace the completed upload")
	assert.Equal(t, int64(len("new content")), got.Size())
	assert.True(t, found, "the in-progress virtual entry must keep the cache retained")
}

func TestDirOperationsDoNotWaitForSlowChildListing(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("requires the local test filesystem")
	}
	r := fstest.NewRun(t)
	r.WriteObject(context.Background(), "parent/slow/file", "slow", t1)
	r.WriteObject(context.Background(), "parent/sibling/file", "sibling", t1)

	t.Run("parent listing", func(t *testing.T) {
		_, f, parent, slow := setupBlockedListing(t, r.Fremote)
		slowDone := startBlockedListing(t, f, slow)
		parentDone := make(chan error, 1)
		go func() {
			_, err := parent.ReadDirAll()
			parentDone <- err
		}()
		select {
		case err := <-parentDone:
			require.NoError(t, err)
		case <-time.After(200 * time.Millisecond):
			waitForListing(t, f, slowDone)
			select {
			case err := <-parentDone:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("parent listing did not finish after release")
			}
			t.Fatal("parent listing waited for the slow child listing")
		}
		waitForListing(t, f, slowDone)
	})

	t.Run("slow child lookup", func(t *testing.T) {
		vfs, f, _, slow := setupBlockedListing(t, r.Fremote)
		slowDone := startBlockedListing(t, f, slow)
		lookupDone := make(chan error, 1)
		go func() {
			_, err := vfs.Stat("parent/slow/file")
			lookupDone <- err
		}()
		select {
		case err := <-lookupDone:
			t.Fatalf("slow child lookup completed before listing release: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
		waitForListing(t, f, slowDone)
		select {
		case err := <-lookupDone:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("slow child lookup did not finish after release")
		}
	})

	t.Run("expired parent cache", func(t *testing.T) {
		vfs, f, parent, slow := setupBlockedListing(t, r.Fremote)
		parent.mu.Lock()
		parent.read = time.Now().Add(-time.Hour)
		parent.mu.Unlock()
		slowDone := startBlockedListing(t, f, slow)
		lookupDone := make(chan error, 1)
		go func() {
			_, err := vfs.Stat("parent/sibling/file")
			lookupDone <- err
		}()
		select {
		case err := <-lookupDone:
			require.NoError(t, err)
		case <-time.After(200 * time.Millisecond):
			waitForListing(t, f, slowDone)
			select {
			case err := <-lookupDone:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("sibling lookup did not finish after release")
			}
			t.Fatal("sibling lookup waited for the slow child listing")
		}
		waitForListing(t, f, slowDone)
	})

	t.Run("invalidated listing", func(t *testing.T) {
		vfs, f, _, slow := setupBlockedListing(t, r.Fremote)
		slowDone := startBlockedListing(t, f, slow)
		r.WriteObject(context.Background(), "parent/slow/new", "new", t2)
		invalidated := make(chan struct{})
		go func() {
			slow.invalidateDir("parent/slow")
			close(invalidated)
		}()
		select {
		case <-invalidated:
		case <-time.After(200 * time.Millisecond):
			waitForListing(t, f, slowDone)
			select {
			case <-invalidated:
			case <-time.After(time.Second):
				t.Fatal("cache invalidation did not finish after release")
			}
			t.Fatal("cache invalidation waited for the slow child listing")
		}
		waitForListing(t, f, slowDone)
		_, err := vfs.Stat("parent/slow/new")
		require.NoError(t, err)
	})
}

func TestDirReadDirAll(t *testing.T) {
	r, vfs := newTestVFS(t)

	file1 := r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
	file2 := r.WriteObject(context.Background(), "dir/file2", "file2- contents", t2)
	file3 := r.WriteObject(context.Background(), "dir/subdir/file3", "file3-- contents", t3)
	r.CheckRemoteItems(t, file1, file2, file3)

	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	dir := node.(*Dir)

	checkListing(t, dir, []string{"file1,14,false", "file2,15,false", "subdir,0,true"})

	node, err = vfs.Stat("")
	require.NoError(t, err)
	root := node.(*Dir)

	checkListing(t, root, []string{"dir,0,true"})

	node, err = vfs.Stat("dir/subdir")
	require.NoError(t, err)
	subdir := node.(*Dir)

	checkListing(t, subdir, []string{"file3,16,false"})

	t.Run("Virtual", func(t *testing.T) {
		// Add some virtual entries and check what happens
		dir.AddVirtual("virtualFile", 17, false)
		dir.AddVirtual("virtualDir", 0, true)
		// Remove some existing entries
		dir.DelVirtual("file2")
		dir.DelVirtual("subdir")

		checkListing(t, dir, []string{"file1,14,false", "virtualDir,0,true", "virtualFile,17,false"})

		// Now action the deletes and uploads
		_ = r.WriteObject(context.Background(), "dir/virtualFile", "virtualFile contents", t1)
		_ = r.WriteObject(context.Background(), "dir/virtualDir/testFile", "testFile contents", t1)
		o, err := r.Fremote.NewObject(context.Background(), "dir/file2")
		require.NoError(t, err)
		require.NoError(t, o.Remove(context.Background()))
		require.NoError(t, operations.Purge(context.Background(), r.Fremote, "dir/subdir"))

		// Force a directory reload...
		dir.invalidateDir("dir")

		checkListing(t, dir, []string{"file1,14,false", "virtualDir,0,true", "virtualFile,20,false"})

		// check no virtuals left
		dir.mu.Lock()
		assert.Nil(t, dir.virtual)
		dir.mu.Unlock()

		// Add some virtual entries and check what happens
		dir.AddVirtual("virtualFile2", 100, false)
		dir.AddVirtual("virtualDir2", 0, true)
		// Remove some existing entries
		dir.DelVirtual("file1")

		checkListing(t, dir, []string{"virtualDir,0,true", "virtualDir2,0,true", "virtualFile,20,false", "virtualFile2,100,false"})

		// Force a directory reload...
		dir.invalidateDir("dir")

		want := []string{"file1,14,false", "virtualDir,0,true", "virtualDir2,0,true", "virtualFile,20,false", "virtualFile2,100,false"}
		features := r.Fremote.Features()
		if features.CanHaveEmptyDirectories {
			// snip out virtualDir2 which will only be present if can't have empty dirs
			want = slices.Delete(want, 2, 3)
		}
		checkListing(t, dir, want)

		// Check that forgetting the root doesn't invalidate the virtual entries
		root.ForgetAll()

		checkListing(t, dir, want)
	})
}

func TestDirOpen(t *testing.T) {
	_, _, dir, _ := dirCreate(t)

	fd, err := dir.Open(os.O_RDONLY)
	require.NoError(t, err)
	_, ok := fd.(*DirHandle)
	assert.True(t, ok)
	require.NoError(t, fd.Close())

	_, err = dir.Open(os.O_WRONLY)
	assert.Equal(t, EPERM, err)
}

func TestDirCreate(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	before := time.Now()
	file, err := dir.Create("potato", os.O_WRONLY|os.O_CREATE)
	require.NoError(t, err)
	assert.Equal(t, int64(0), file.Size())
	assert.WithinRange(t, dir.ModTime(), before, time.Now())

	fd, err := file.Open(os.O_WRONLY | os.O_CREATE)
	require.NoError(t, err)

	// FIXME Note that this fails with the current implementation
	// until the file has been opened.

	// file2, err := vfs.Stat("dir/potato")
	// require.NoError(t, err)
	// assert.Equal(t, file, file2)

	n, err := fd.Write([]byte("hello"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	require.NoError(t, fd.Close())

	file2, err := vfs.Stat("dir/potato")
	require.NoError(t, err)
	assert.Equal(t, int64(5), file2.Size())

	// Try creating the file again - make sure we get the same file node
	file3, err := dir.Create("potato", os.O_RDWR|os.O_CREATE)
	require.NoError(t, err)
	assert.Equal(t, int64(5), file3.Size())
	assert.Equal(t, fmt.Sprintf("%p", file), fmt.Sprintf("%p", file3), "didn't return same node")

	// Test read only fs creating new
	vfs.Opt.ReadOnly = true
	_, err = dir.Create("sausage", os.O_WRONLY|os.O_CREATE)
	assert.Equal(t, EROFS, err)
}

func TestDirMkdir(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	_, err := dir.Mkdir("file1")
	assert.Error(t, err)

	before := time.Now()
	sub, err := dir.Mkdir("sub")
	assert.NoError(t, err)
	assert.WithinRange(t, dir.ModTime(), before, time.Now())

	// check the vfs
	checkListing(t, dir, []string{"file1,14,false", "sub,0,true"})
	checkListing(t, sub, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir", "dir/sub"}, r.Fremote.Precision())

	vfs.Opt.ReadOnly = true
	_, err = dir.Mkdir("sausage")
	assert.Equal(t, EROFS, err)
}

func TestDirMkdirSub(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	_, err := dir.Mkdir("file1")
	assert.Error(t, err)

	sub, err := dir.Mkdir("sub")
	assert.NoError(t, err)

	subsub, err := sub.Mkdir("subsub")
	assert.NoError(t, err)

	// check the vfs
	checkListing(t, dir, []string{"file1,14,false", "sub,0,true"})
	checkListing(t, sub, []string{"subsub,0,true"})
	checkListing(t, subsub, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir", "dir/sub", "dir/sub/subsub"}, r.Fremote.Precision())

	vfs.Opt.ReadOnly = true
	_, err = dir.Mkdir("sausage")
	assert.Equal(t, EROFS, err)
}

// TestDirUnsafeName checks that a name which isn't a single safe path
// element is refused by everything which creates a node, so it can't
// build a path outside the directory. At the root path.Join("", "..")
// preserves the "..", so this would otherwise make a node whose path is
// outside the VFS root.
func TestDirUnsafeName(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	root, err := vfs.Root()
	require.NoError(t, err)

	for _, d := range []*Dir{root, dir} {
		for _, name := range []string{"", ".", "..", "sub/dir", "../escape", "escape/.."} {
			t.Run(fmt.Sprintf("%q in %q", name, d.Path()), func(t *testing.T) {
				_, err := d.Mkdir(name)
				assert.Equal(t, EINVAL, err, "Mkdir")

				_, err = d.Create(name, os.O_WRONLY|os.O_CREATE)
				assert.Equal(t, EINVAL, err, "Create")

				err = dir.Rename("file1", name, d)
				assert.Equal(t, EINVAL, err, "Rename")

				// The source name is only looked up so isn't found
				err = d.Rename(name, "renamed", dir)
				assert.Equal(t, ENOENT, err, "Rename source")
			})
		}
	}

	// such a name can't be looked up either
	_, err = vfs.Stat("..")
	assert.Equal(t, ENOENT, err)
	_, err = vfs.Stat("../escape")
	assert.Equal(t, ENOENT, err)

	// check nothing was made in the vfs or the underlying r.Fremote
	checkListing(t, root, []string{"dir,0,true"})
	checkListing(t, dir, []string{"file1,14,false"})
	r.CheckRemoteItems(t, file1)
}

func TestDirRemove(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	// check directory is there
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	assert.True(t, node.IsDir())

	err = dir.Remove()
	assert.Equal(t, ENOTEMPTY, err)

	// Delete the sub file
	node, err = vfs.Stat("dir/file1")
	require.NoError(t, err)
	err = node.Remove()
	require.NoError(t, err)

	// Remove the now empty directory
	err = dir.Remove()
	require.NoError(t, err)

	// check directory is not there
	_, err = vfs.Stat("dir")
	assert.Equal(t, ENOENT, err)

	// check the vfs
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.Remove()
	assert.Equal(t, EROFS, err)
}

// Removing a directory leaves no virtual entries counted in its parent, so the
// parent can still forget its cache.
func TestDirRemoveVirtuals(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)
	root, err := vfs.Root()
	require.NoError(t, err)

	// Remove the directory's contents and then the directory, before a
	// listing has confirmed the contents are gone.
	require.NoError(t, dir.RemoveName("file1"))
	require.NoError(t, root.RemoveName("dir"))

	assert.False(t, root.ForgetAll(), "root holds virtual entries after rmdir")

	dir.ForgetAll()
	assert.False(t, root.ForgetAll(), "root holds virtual entries after the removed dir is forgotten")
}

func TestDirRemoveAll(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	// Remove the directory and contents
	err := dir.RemoveAll()
	require.NoError(t, err)

	// check the vfs
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string(nil))

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.RemoveAll()
	assert.Equal(t, EROFS, err)
}

func TestDirRemoveName(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)

	before := time.Now()
	err := dir.RemoveName("file1")
	require.NoError(t, err)
	assert.WithinRange(t, dir.ModTime(), before, time.Now())
	checkListing(t, dir, []string(nil))
	root, err := vfs.Root()
	require.NoError(t, err)
	checkListing(t, root, []string{"dir,0,true"})

	// check the underlying r.Fremote
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{"dir"}, r.Fremote.Precision())

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.RemoveName("potato")
	assert.Equal(t, EROFS, err)
}

func TestDirRename(t *testing.T) {
	r, vfs, dir, file1 := dirCreate(t)

	features := r.Fremote.Features()
	if features.DirMove == nil && features.Move == nil && features.Copy == nil {
		t.Skip("can't rename directories")
	}

	file3 := r.WriteObject(context.Background(), "dir/file3", "file3 contents!", t1)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir"}, r.Fremote.Precision())

	root, err := vfs.Root()
	require.NoError(t, err)

	err = dir.Rename("not found", "tuba", dir)
	assert.Equal(t, ENOENT, err)

	// Rename a directory
	err = root.Rename("dir", "dir2", root)
	assert.NoError(t, err)
	checkListing(t, root, []string{"dir2,0,true"})
	checkListing(t, dir, []string{"file1,14,false", "file3,15,false"})

	// check the underlying r.Fremote
	file1.Path = "dir2/file1"
	file3.Path = "dir2/file3"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir2"}, r.Fremote.Precision())

	// refetch dir
	node, err := vfs.Stat("dir2")
	assert.NoError(t, err)
	dir = node.(*Dir)

	// Rename a file
	before := time.Now()
	err = dir.Rename("file1", "file2", root)
	assert.NoError(t, err)
	assert.WithinRange(t, dir.ModTime(), before, time.Now())
	checkListing(t, root, []string{"dir2,0,true", "file2,14,false"})
	checkListing(t, dir, []string{"file3,15,false"})

	// check the underlying r.Fremote
	file1.Path = "file2"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file3}, []string{"dir2"}, r.Fremote.Precision())

	// Rename a file on top of another file
	err = root.Rename("file2", "file3", dir)
	assert.NoError(t, err)
	checkListing(t, root, []string{"dir2,0,true"})
	checkListing(t, dir, []string{"file3,14,false"})

	// check the underlying r.Fremote
	file1.Path = "dir2/file3"
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"dir2"}, r.Fremote.Precision())

	// rename an empty directory
	_, err = root.Mkdir("empty directory")
	assert.NoError(t, err)
	checkListing(t, root, []string{
		"dir2,0,true",
		"empty directory,0,true",
	})
	err = root.Rename("empty directory", "renamed empty directory", root)
	assert.NoError(t, err)
	checkListing(t, root, []string{
		"dir2,0,true",
		"renamed empty directory,0,true",
	})
	// ...we don't check the underlying f.Fremote because on
	// bucket-based remotes the directory won't be there

	// read only check
	vfs.Opt.ReadOnly = true
	err = dir.Rename("potato", "tuba", dir)
	assert.Equal(t, EROFS, err)

	// Rename a dir, check that key was correctly renamed in dir.parent.items
	vfs.Opt.ReadOnly = false
	_, ok := dir.parent.items["dir2"]
	assert.True(t, ok, "dir.parent.items should have 'dir2' key before rename")
	_, ok = dir.parent.items["dir3"]
	assert.False(t, ok, "dir.parent.items should not have 'dir3' key before rename")
	dir.renameTree("dir3") // rename dir2 to dir3
	_, ok = dir.parent.items["dir2"]
	assert.False(t, ok, "dir.parent.items should not have 'dir2' key after rename")
	d, ok := dir.parent.items["dir3"]
	assert.True(t, ok, fmt.Sprintf("expected to find 'dir3' key in dir.parent.items after rename, got %v", dir.parent.items))
	assert.Equal(t, dir, d, `expected renamed dir to match value of dir.parent.items["dir3"]`)
}

func TestDirStructSize(t *testing.T) {
	t.Logf("Dir struct has size %d bytes", unsafe.Sizeof(Dir{}))
}

// Check that open files appear in the directory listing properly after a forget
func TestDirFileOpen(t *testing.T) {
	_, vfs, dir, _ := dirCreate(t)

	assert.False(t, dir.hasVirtual())
	assert.False(t, dir.parent.hasVirtual())

	_, err := dir.Mkdir("sub")
	require.NoError(t, err)

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	fd0, err := vfs.Create("dir/sub/file0")
	require.NoError(t, err)
	_, err = fd0.Write([]byte("hello"))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, fd0.Close())
	}()

	fd2, err := vfs.Create("dir/sub/file2")
	require.NoError(t, err)
	_, err = fd2.Write([]byte("hello world!"))
	require.NoError(t, err)
	require.NoError(t, fd2.Close())
	assert.True(t, dir.hasVirtual())

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	// Now forget the directory
	hasVirtual := dir.parent.ForgetAll()
	assert.True(t, hasVirtual)

	assert.True(t, dir.hasVirtual())
	assert.True(t, dir.parent.hasVirtual())

	// Check the files can still be found
	fi, err := vfs.Stat("dir/sub/file0")
	require.NoError(t, err)
	assert.Equal(t, int64(5), fi.Size())

	fi, err = vfs.Stat("dir/sub/file2")
	require.NoError(t, err)
	assert.Equal(t, int64(12), fi.Size())
}

func TestDirEntryModTimeInvalidation(t *testing.T) {
	r, vfs := newTestVFS(t)
	features := r.Fremote.Features()
	if !features.DirModTimeUpdatesOnWrite {
		t.Skip("Need DirModTimeUpdatesOnWrite")
	}
	if features.IsLocal && runtime.GOOS == "windows" {
		t.Skip("dirent modtime is unreliable on Windows filesystems")
	}

	r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)

	// Read the modtime of the directory fresh
	vfs.FlushDirCache()
	node, err := vfs.Stat("dir")
	require.NoError(t, err)
	modTime1 := node.(*Dir).DirEntry().ModTime(context.Background())

	// Wait some time (we wait for Precision+10%), then write another file
	// which should update the ModTime of the directory.
	prec := (11 * vfs.f.Precision()) / 10
	time.Sleep(max(100*time.Millisecond, prec))
	r.WriteObject(context.Background(), "dir/file2", "file2 contents", t2)

	// Read the modtime of the directory fresh again - it should have changed
	vfs.FlushDirCache()
	node2, err := vfs.Stat("dir")
	require.NoError(t, err)
	modTime2 := node2.(*Dir).DirEntry().ModTime(context.Background())

	// ModTime of directory must be different after second file was written.
	if modTime1.Equal(modTime2) {
		t.Error("ModTime not invalidated")
	}
}

func TestDirMetadataExtension(t *testing.T) {
	r, vfs, dir, _ := dirCreate(t)
	root, err := vfs.Root()
	require.NoError(t, err)
	features := r.Fremote.Features()

	checkListing(t, dir, []string{"file1,14,false"})
	checkListing(t, root, []string{"dir,0,true"})

	node, err := vfs.Stat("dir/file1")
	require.NoError(t, err)
	require.True(t, node.IsFile())

	node, err = vfs.Stat("dir")
	require.NoError(t, err)
	require.True(t, node.IsDir())

	// Check metadata files do not exist
	_, err = vfs.Stat("dir/file1.metadata")
	require.Error(t, err, ENOENT)
	_, err = vfs.Stat("dir.metadata")
	require.Error(t, err, ENOENT)

	// Configure metadata extension
	vfs.Opt.MetadataExtension = ".metadata"

	// Check metadata for file does exist
	node, err = vfs.Stat("dir/file1.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	size := node.Size()
	assert.Greater(t, size, int64(1))
	modTime := node.ModTime()

	// ...and is now in the listing
	checkListing(t, dir, []string{"file1,14,false", fmt.Sprintf("file1.metadata,%d,false", size)})

	// ...and is a JSON blob with correct "mtime" key
	blob, err := vfs.ReadFile("dir/file1.metadata")
	require.NoError(t, err)
	var metadata map[string]string
	err = json.Unmarshal(blob, &metadata)
	require.NoError(t, err)
	if features.ReadMetadata {
		assert.Equal(t, modTime.Format(time.RFC3339Nano), metadata["mtime"])
	}

	// Check metadata for dir does exist
	node, err = vfs.Stat("dir.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	size = node.Size()
	assert.Greater(t, size, int64(1))
	modTime = node.ModTime()

	// ...and is now in the listing
	checkListing(t, root, []string{"dir,0,true", fmt.Sprintf("dir.metadata,%d,false", size)})

	// ...and is a JSON blob with correct "mtime" key
	blob, err = vfs.ReadFile("dir.metadata")
	require.NoError(t, err)
	clear(metadata)
	err = json.Unmarshal(blob, &metadata)
	require.NoError(t, err)
	if features.ReadDirMetadata {
		assert.Equal(t, modTime.Format(time.RFC3339Nano), metadata["mtime"])
	}

	// Check metadata for a file being written, which has no object
	// yet, exists and is empty
	fd, err := vfs.OpenFile("dir/newfile", os.O_WRONLY|os.O_CREATE, 0666)
	require.NoError(t, err)
	node, err = vfs.Stat("dir/newfile.metadata")
	require.NoError(t, err)
	require.True(t, node.IsFile())
	blob, err = vfs.ReadFile("dir/newfile.metadata")
	require.NoError(t, err)
	assert.Equal(t, "{}", string(blob))
	err = fd.Close()
	if !errors.Is(err, fs.ErrorCantUploadEmptyFiles) {
		require.NoError(t, err)
	}
}

// Check that renaming a directory leaves its parent's directory entries alone,
// so it can't corrupt the parent's map while the parent is iterating it.
func TestDirRenameParentEntries(t *testing.T) {
	_, vfs := newTestVFS(t)

	root, err := vfs.Root()
	require.NoError(t, err)
	dir, err := root.Mkdir("dir")
	require.NoError(t, err)

	// Hold the root's read lock, as ForgetAll and ReadDirAll do while they
	// iterate the root's entries, and rename the directory underneath it.
	root.mu.RLock()
	defer root.mu.RUnlock()
	before := slices.Sorted(maps.Keys(root.items))

	done := make(chan struct{})
	go func() {
		defer close(done)
		dir.rename(root, fs.NewDir("dir2", t1))
	}()
	<-done

	assert.Equal(t, before, slices.Sorted(maps.Keys(root.items)))
}

// TestDirModTimeRace checks that re-reading a parent's entries doesn't
// race with reading the modification time of a child directory.
func TestDirModTimeRace(t *testing.T) {
	_, _, dir, _ := dirCreate(t)
	root := dir.parent
	require.NotNil(t, root)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = dir.ModTime()
			}
		}
	}()
	for range 2000 {
		entries := fs.DirEntries{fs.NewDir("dir", time.Now())}
		root.mu.Lock()
		err := root._readDirFromEntries(entries, nil, time.Now())
		root.mu.Unlock()
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
}
