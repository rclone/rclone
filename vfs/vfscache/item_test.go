package vfscache

// FIXME need to test async writeback here

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/lib/ranges"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var zeroes = string(make([]byte, 100))

func newItemTestCache(t *testing.T) (r *fstest.Run, c *Cache) {
	opt := vfscommon.Opt

	// Disable the cache cleaner as it interferes with these tests
	opt.CachePollInterval = 0

	// Disable synchronous write
	opt.WriteBack = 0

	// Disable handle caching so existing tests get immediate close behavior
	opt.HandleCaching = 0

	return newTestCacheOpt(t, opt)
}

// Check the object has contents
func checkObject(t *testing.T, r *fstest.Run, remote string, contents string) {
	obj, err := r.Fremote.NewObject(context.Background(), remote)
	require.NoError(t, err)
	in, err := obj.Open(context.Background())
	require.NoError(t, err)
	buf, err := io.ReadAll(in)
	require.NoError(t, err)
	require.NoError(t, in.Close())
	assert.Equal(t, contents, string(buf))
}

func newFileLength(t *testing.T, r *fstest.Run, c *Cache, remote string, length int) (contents string, obj fs.Object, item *Item) {
	contents = random.String(length)
	r.WriteObject(context.Background(), remote, contents, time.Now())
	item, _ = c.get(remote)
	obj, err := r.Fremote.NewObject(context.Background(), remote)
	require.NoError(t, err)
	return
}

func newFile(t *testing.T, r *fstest.Run, c *Cache, remote string) (contents string, obj fs.Object, item *Item) {
	return newFileLength(t, r, c, remote, 100)
}

func TestItemExists(t *testing.T) {
	_, c := newItemTestCache(t)
	item, _ := c.get("potato")

	assert.False(t, item.Exists())
	require.NoError(t, item.Open(nil))
	assert.True(t, item.Exists())
	require.NoError(t, item.Close(nil))
	assert.True(t, item.Exists())
	item.remove("test")
	assert.False(t, item.Exists())
}

func TestItemGetSize(t *testing.T) {
	r, c := newItemTestCache(t)
	item, _ := c.get("potato")
	require.NoError(t, item.Open(nil))

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(0), size)

	n, err := item.WriteAt([]byte("hello"), 0)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(5), size)

	require.NoError(t, item.Close(nil))
	checkObject(t, r, "potato", "hello")
}

func TestItemDirty(t *testing.T) {
	r, c := newItemTestCache(t)
	item, _ := c.get("potato")
	require.NoError(t, item.Open(nil))

	assert.Equal(t, false, item.IsDirty())

	n, err := item.WriteAt([]byte("hello"), 0)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	assert.Equal(t, true, item.IsDirty())

	require.NoError(t, item.Close(nil))

	// Sync writeback so expect clean here
	assert.Equal(t, false, item.IsDirty())

	item.Dirty()

	assert.Equal(t, true, item.IsDirty())
	checkObject(t, r, "potato", "hello")
}

func TestItemSync(t *testing.T) {
	_, c := newItemTestCache(t)
	item, _ := c.get("potato")

	require.Error(t, item.Sync())

	require.NoError(t, item.Open(nil))

	require.NoError(t, item.Sync())

	require.NoError(t, item.Close(nil))
}

func TestItemTruncateNew(t *testing.T) {
	r, c := newItemTestCache(t)
	item, _ := c.get("potato")

	require.Error(t, item.Truncate(0))

	require.NoError(t, item.Open(nil))

	require.NoError(t, item.Truncate(100))

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(100), size)

	// Check the Close callback works
	callbackCalled := false
	callback := func(o fs.Object) {
		callbackCalled = true
		assert.Equal(t, "potato", o.Remote())
		assert.Equal(t, int64(100), o.Size())
	}
	require.NoError(t, item.Close(callback))
	assert.True(t, callbackCalled)

	checkObject(t, r, "potato", zeroes)
}

func TestItemTruncateExisting(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")

	require.Error(t, item.Truncate(40))
	checkObject(t, r, "existing", contents)

	require.NoError(t, item.Open(obj))

	require.NoError(t, item.Truncate(40))

	require.NoError(t, item.Truncate(60))

	require.NoError(t, item.Close(nil))

	checkObject(t, r, "existing", contents[:40]+zeroes[:20])
}

func TestItemTruncateShrinkUncached(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")

	// Shrink a file which hasn't been read so the downloader has to
	// fetch the kept part of the file on close.
	require.NoError(t, item.Open(obj))
	require.NoError(t, item.Truncate(40))
	require.NoError(t, item.Close(nil))

	checkObject(t, r, "existing", contents[:40])
}

func TestItemReadAt(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")
	buf := make([]byte, 10)

	_, err := item.ReadAt(buf, 10)
	require.Error(t, err)

	require.NoError(t, item.Open(obj))

	n, err := item.ReadAt(buf, 10)
	assert.Equal(t, 10, n)
	require.NoError(t, err)
	assert.Equal(t, contents[10:20], string(buf[:n]))

	n, err = item.ReadAt(buf, 95)
	assert.Equal(t, 5, n)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, contents[95:], string(buf[:n]))

	n, err = item.ReadAt(buf, 1000)
	assert.Equal(t, 0, n)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, contents[:0], string(buf[:n]))

	n, err = item.ReadAt(buf, -1)
	assert.Equal(t, 0, n)
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, contents[:0], string(buf[:n]))

	require.NoError(t, item.Close(nil))
}

func TestItemWriteAtNew(t *testing.T) {
	r, c := newItemTestCache(t)
	item, _ := c.get("potato")
	buf := make([]byte, 10)

	_, err := item.WriteAt(buf, 10)
	require.Error(t, err)

	require.NoError(t, item.Open(nil))

	assert.Equal(t, int64(0), item.getDiskSize())

	n, err := item.WriteAt([]byte("HELLO"), 10)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	// FIXME we account for the sparse data we've "written" to
	// disk here so this is actually 5 bytes higher than expected
	assert.Equal(t, int64(15), item.getDiskSize())

	n, err = item.WriteAt([]byte("THEND"), 20)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	assert.Equal(t, int64(25), item.getDiskSize())

	require.NoError(t, item.Close(nil))

	checkObject(t, r, "potato", zeroes[:10]+"HELLO"+zeroes[:5]+"THEND")
}

func TestItemWriteAtExisting(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")

	require.NoError(t, item.Open(obj))

	n, err := item.WriteAt([]byte("HELLO"), 10)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	n, err = item.WriteAt([]byte("THEND"), 95)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	n, err = item.WriteAt([]byte("THEVERYEND"), 120)
	require.NoError(t, err)
	assert.Equal(t, 10, n)

	require.NoError(t, item.Close(nil))

	checkObject(t, r, "existing", contents[:10]+"HELLO"+contents[15:95]+"THEND"+zeroes[:20]+"THEVERYEND")
}

func TestItemLoadMeta(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")
	_ = contents

	// Open the object to create metadata for it
	require.NoError(t, item.Open(obj))
	require.NoError(t, item.Close(nil))
	info := item.info

	// Remove the item from the cache
	c.mu.Lock()
	delete(c.item, item.name)
	c.mu.Unlock()

	// Reload the item so we have to load the metadata
	item2, _ := c._get("existing")
	require.NoError(t, item2.Open(obj))
	info2 := item.info
	require.NoError(t, item2.Close(nil))

	// Check that the item is different
	assert.NotEqual(t, item, item2)
	// ... but the info is the same
	assert.Equal(t, info, info2)
}

func TestItemReload(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")
	_ = contents

	// Open the object to create metadata for it
	require.NoError(t, item.Open(obj))

	// Make it dirty
	n, err := item.WriteAt([]byte("THEENDMYFRIEND"), 95)
	require.NoError(t, err)
	assert.Equal(t, 14, n)
	assert.True(t, item.IsDirty())

	// Close the file to pacify Windows, but don't call item.Close()
	item.mu.Lock()
	require.NoError(t, item.fd.Close())
	item.fd = nil
	item.mu.Unlock()

	// Remove the item from the cache
	c.mu.Lock()
	delete(c.item, item.name)
	c.mu.Unlock()

	// Reload the item so we have to load the metadata and restart
	// the transfer
	item2, _ := c._get("existing")
	require.NoError(t, item2.reload(context.Background()))
	assert.False(t, item2.IsDirty())

	// Check that the item is different
	assert.NotEqual(t, item, item2)

	// And check the contents got written back to the remote
	checkObject(t, r, "existing", contents[:95]+"THEENDMYFRIEND")

	// And check that AddVirtual was called
	assert.Equal(t, []avInfo{
		{Remote: "existing", Size: 109, IsDir: false},
	}, avInfos)
}

func TestItemReloadRemoteGone(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")
	_ = contents

	// Open the object to create metadata for it
	require.NoError(t, item.Open(obj))

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(100), size)

	// Read something to instantiate the cache file
	buf := make([]byte, 10)
	_, err = item.ReadAt(buf, 10)
	require.NoError(t, err)

	// Test cache file present
	_, err = os.Stat(item.c.toOSPath(item.name))
	require.NoError(t, err)

	require.NoError(t, item.Close(nil))

	// Remove the remote object
	require.NoError(t, obj.Remove(context.Background()))

	// Re-open with no object
	require.NoError(t, item.Open(nil))

	// Check size is now 0
	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(0), size)

	// Test cache file is now empty
	fi, err := os.Stat(item.c.toOSPath(item.name))
	require.NoError(t, err)
	assert.Equal(t, int64(0), fi.Size())

	require.NoError(t, item.Close(nil))
}

func TestItemReloadCacheStale(t *testing.T) {
	r, c := newItemTestCache(t)

	contents, obj, item := newFile(t, r, c, "existing")

	// Open the object to create metadata for it
	require.NoError(t, item.Open(obj))

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(100), size)

	// Read something to instantiate the cache file
	buf := make([]byte, 10)
	_, err = item.ReadAt(buf, 10)
	require.NoError(t, err)

	// Test cache file present
	_, err = os.Stat(item.c.toOSPath(item.name))
	require.NoError(t, err)

	require.NoError(t, item.Close(nil))

	// Update the remote to something different
	contents2, obj, item := newFileLength(t, r, c, "existing", 110)
	assert.NotEqual(t, contents, contents2)

	// Re-open with updated object
	oldFingerprint := item.info.Fingerprint
	assert.NotEqual(t, "", oldFingerprint)
	require.NoError(t, item.Open(obj))

	// Make sure fingerprint was updated
	assert.NotEqual(t, oldFingerprint, item.info.Fingerprint)
	assert.NotEqual(t, "", item.info.Fingerprint)

	// Check size is now 110
	size, err = item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(110), size)

	// Test cache file is now correct size
	fi, err := os.Stat(item.c.toOSPath(item.name))
	require.NoError(t, err)
	assert.Equal(t, int64(110), fi.Size())

	// Write to the file to make it dirty
	// This checks we aren't reusing stale data
	n, err := item.WriteAt([]byte("HELLO"), 0)
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Equal(t, true, item.IsDirty())

	require.NoError(t, item.Close(nil))

	// Now check with all that swizzling stuff around that the
	// object is correct

	checkObject(t, r, "existing", "HELLO"+contents2[5:])
}

// TestItemReloadDirtyBeyondRemote checks that reloading a dirty cache
// item whose cache file has grown larger than the remote object
// recovers what it can from the cache file instead of failing with
// "invalid seek position".
func TestItemReloadDirtyBeyondRemote(t *testing.T) {
	r, c := newItemTestCache(t)

	// Small remote object (100 bytes)
	_, obj, item := newFile(t, r, c, "existing")

	// Open it and write over and past the end of the remote object,
	// growing the cache file to 200 bytes and making it dirty.
	require.NoError(t, item.Open(obj))
	newContents := random.String(200)
	n, err := item.WriteAt([]byte(newContents), 0)
	require.NoError(t, err)
	assert.Equal(t, 200, n)
	assert.True(t, item.IsDirty())

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(200), size)

	// Simulate an unclean shutdown: the cache file on disk is fully grown
	// but the final range-metadata update was never persisted, so Rs
	// under-reports the parts of the file that are present. Here the
	// remaining present range [0,150) ends beyond the 100 byte remote
	// object, so the missing range [150,200) starts past the end of the
	// remote object.
	item.mu.Lock()
	item.info.Rs = item.info.Rs.Intersection(ranges.Range{Pos: 0, Size: 150})
	require.NoError(t, item._save())
	require.NoError(t, item.fd.Close())
	item.fd = nil
	item.mu.Unlock()

	// Drop the item so reload has to reload the metadata from disk
	c.mu.Lock()
	delete(c.item, item.name)
	c.mu.Unlock()

	// Reload the dirty item. Before the fix this failed trying to download
	// the missing [150,200) range from the 100 byte remote object with
	// "invalid seek position".
	item2, _ := c._get("existing")
	require.NoError(t, item2.reload(context.Background()))
	assert.False(t, item2.IsDirty())

	// The grown contents are recovered from the cache file and written
	// back to the remote.
	checkObject(t, r, "existing", newContents)
}

func TestItemReadWrite(t *testing.T) {
	r, c := newItemTestCache(t)
	const (
		size     = 50*1024*1024 + 123
		fileName = "large"
	)

	item, _ := c.get(fileName)
	require.NoError(t, item.Open(nil))

	// Create the test file
	in := readers.NewPatternReader(size)
	buf := make([]byte, 1024*1024)
	buf2 := make([]byte, 1024*1024)
	offset := int64(0)
	for {
		n, err := in.Read(buf)
		n2, err2 := item.WriteAt(buf[:n], offset)
		offset += int64(n2)
		require.NoError(t, err2)
		require.Equal(t, n, n2)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}

	// Check it is the right size
	readSize, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(size), readSize)

	require.NoError(t, item.Close(nil))

	assert.False(t, item.remove(fileName))

	obj, err := r.Fremote.NewObject(context.Background(), fileName)
	require.NoError(t, err)
	assert.Equal(t, int64(size), obj.Size())

	// read and check a block of size N at offset
	// It returns eof true if the end of file has been reached
	readCheckBuf := func(t *testing.T, in io.ReadSeeker, buf, buf2 []byte, item *Item, offset int64, N int) (n int, eof bool) {
		what := fmt.Sprintf("buf=%p, buf2=%p, item=%p, offset=%d, N=%d", buf, buf2, item, offset, N)
		n, err := item.ReadAt(buf, offset)

		_, err2 := in.Seek(offset, io.SeekStart)
		require.NoError(t, err2, what)
		n2, err2 := in.Read(buf2[:n])
		require.Equal(t, n, n2, what)
		assert.Equal(t, buf[:n], buf2[:n2], what)
		assert.Equal(t, buf[:n], buf2[:n2], what)

		if err == io.EOF {
			return n, true
		}
		require.NoError(t, err, what)
		require.NoError(t, err2, what)
		return n, false
	}
	readCheck := func(t *testing.T, item *Item, offset int64, N int) (n int, eof bool) {
		return readCheckBuf(t, in, buf, buf2, item, offset, N)
	}

	// Read it back sequentially
	t.Run("Sequential", func(t *testing.T) {
		require.NoError(t, item.Open(obj))
		assert.False(t, item.present())
		offset := int64(0)
		for {
			n, eof := readCheck(t, item, offset, len(buf))
			offset += int64(n)
			if eof {
				break
			}
		}
		assert.Equal(t, int64(size), offset)
		require.NoError(t, item.Close(nil))
		assert.False(t, item.remove(fileName))
	})

	// Read it back randomly
	t.Run("Random", func(t *testing.T) {
		require.NoError(t, item.Open(obj))
		assert.False(t, item.present())
		for !item.present() {
			blockSize := rand.Intn(len(buf))
			offset := max(rand.Int63n(size+2*int64(blockSize))-int64(blockSize), 0)
			_, _ = readCheck(t, item, offset, blockSize)
		}
		require.NoError(t, item.Close(nil))
		assert.False(t, item.remove(fileName))
	})

	// Read it back randomly concurrently
	t.Run("RandomConcurrent", func(t *testing.T) {
		require.NoError(t, item.Open(obj))
		assert.False(t, item.present())
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				in := readers.NewPatternReader(size)
				buf := make([]byte, 1024*1024)
				buf2 := make([]byte, 1024*1024)
				for !item.present() {
					blockSize := rand.Intn(len(buf))
					offset := max(rand.Int63n(size+2*int64(blockSize))-int64(blockSize), 0)
					_, _ = readCheckBuf(t, in, buf, buf2, item, offset, blockSize)
				}
			})
		}
		wg.Wait()
		require.NoError(t, item.Close(nil))
		assert.False(t, item.remove(fileName))
	})

	// Read it back in reverse which creates the maximum number of
	// downloaders
	t.Run("Reverse", func(t *testing.T) {
		require.NoError(t, item.Open(obj))
		assert.False(t, item.present())
		offset := int64(size)
		for {
			blockSize := len(buf)
			offset -= int64(blockSize)
			if offset < 0 {
				offset = 0
				blockSize += int(offset)
			}
			_, _ = readCheck(t, item, offset, blockSize)
			if offset == 0 {
				break
			}
		}
		require.NoError(t, item.Close(nil))
		assert.False(t, item.remove(fileName))
	})
}

func newItemTestCacheHandleCaching(t *testing.T, handleCaching time.Duration) (r *fstest.Run, c *Cache) {
	opt := vfscommon.Opt

	// Disable the cache cleaner as it interferes with these tests
	opt.CachePollInterval = 0

	// Disable synchronous write
	opt.WriteBack = 0

	// Set handle caching grace period
	opt.HandleCaching = fs.Duration(handleCaching)

	return newTestCacheOpt(t, opt)
}

func TestItemHandleCaching(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, 1*time.Second)

	contents, obj, item := newFile(t, r, c, "existing")

	// Open, read, and close the item
	require.NoError(t, item.Open(obj))

	buf := make([]byte, 10)
	n, err := item.ReadAt(buf, 0)
	assert.Equal(t, 10, n)
	require.NoError(t, err)
	assert.Equal(t, contents[:10], string(buf[:n]))

	require.NoError(t, item.Close(nil))

	// After close, grace period should keep fd and downloaders alive
	item.mu.Lock()
	assert.NotNil(t, item.fd, "fd should still be open during grace period")
	assert.NotNil(t, item.downloaders, "downloaders should still be alive during grace period")
	assert.NotNil(t, item.graceTimer, "grace timer should be set")
	item.mu.Unlock()

	// Re-open the item - should reuse existing fd and downloaders
	require.NoError(t, item.Open(obj))

	// Read data to verify it works
	n, err = item.ReadAt(buf, 10)
	assert.Equal(t, 10, n)
	require.NoError(t, err)
	assert.Equal(t, contents[10:20], string(buf[:n]))

	// Close again
	require.NoError(t, item.Close(nil))

	// Wait for grace period to expire
	time.Sleep(1500 * time.Millisecond)

	// After grace period, fd and downloaders should be cleaned up
	item.mu.Lock()
	assert.Nil(t, item.fd, "fd should be closed after grace period")
	assert.Nil(t, item.downloaders, "downloaders should be closed after grace period")
	assert.Nil(t, item.graceTimer, "grace timer should be nil after expiry")
	item.mu.Unlock()
}

func TestItemHandleCachingDisabled(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, 0)

	contents, obj, item := newFile(t, r, c, "existing")
	_ = contents

	// Open and close the item
	require.NoError(t, item.Open(obj))
	require.NoError(t, item.Close(nil))

	// With handle caching disabled, fd and downloaders should be immediately closed
	item.mu.Lock()
	assert.Nil(t, item.fd, "fd should be closed immediately when handle caching disabled")
	assert.Nil(t, item.downloaders, "downloaders should be closed immediately when handle caching disabled")
	assert.Nil(t, item.graceTimer, "grace timer should not be set when handle caching disabled")
	item.mu.Unlock()
}

func TestItemHandleCachingReset(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, 1*time.Second)

	_, obj, item := newFile(t, r, c, "existing")

	// Open, read (to instantiate cache), and close the item
	require.NoError(t, item.Open(obj))

	buf := make([]byte, 10)
	_, err := item.ReadAt(buf, 0)
	require.NoError(t, err)

	require.NoError(t, item.Close(nil))

	// Grace timer should be active
	item.mu.Lock()
	assert.NotNil(t, item.graceTimer, "grace timer should be set")
	item.mu.Unlock()

	// Reset should skip the item during grace period
	rr, _, err := item.Reset()
	require.NoError(t, err)
	assert.Equal(t, SkippedGrace, rr)

	// Grace timer should still be active
	item.mu.Lock()
	assert.NotNil(t, item.graceTimer, "grace timer should still be set after skipped reset")
	item.mu.Unlock()

	// Wait for grace period to expire then reset should remove the item
	time.Sleep(1500 * time.Millisecond)

	rr, _, err = item.Reset()
	require.NoError(t, err)
	assert.Equal(t, RemovedNotInUse, rr)
}

// TestItemHandleCachingReopenDuringGraceClose reproduces a race between
// reopening an item and the grace-period close firing for it.
//
// closeAfterGrace clears the grace timer and then runs the actual close,
// which temporarily drops item.mu while it tears down the downloaders -
// at that point the file handle is still open. A reopen landing in that
// window used to see no grace timer and a live fd and fail _createFile
// with "internal error: didn't Close file".
func TestItemHandleCachingReopenDuringGraceClose(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, 10*time.Second)

	_, obj, item := newFile(t, r, c, "existing")
	buf := make([]byte, 1)

	const iterations = 50
	for i := range iterations {
		// Open, read (to create a downloader) and close so a grace
		// timer is pending with the fd and downloaders still alive.
		require.NoError(t, item.Open(obj))
		_, err := item.ReadAt(buf, 0)
		require.NoError(t, err)
		require.NoError(t, item.Close(nil))

		// Drive the grace close ourselves so we can race it against a
		// reopen. Hold item.mu and park both the close (A) and the
		// reopen (B) on the lock with A queued first. When we release,
		// A runs the close, which drops item.mu to tear down the
		// downloaders, and B - already waiting - grabs it in that
		// window and observes the still-open fd.
		item.mu.Lock()
		require.NotNil(t, item.graceTimer, "grace timer should be set after close")
		item.graceTimer.Stop()

		var openErr error
		var wg sync.WaitGroup
		wg.Add(2)
		startA := make(chan struct{})
		startB := make(chan struct{})
		go func() {
			defer wg.Done()
			<-startA
			item.closeAfterGrace()
		}()
		go func() {
			defer wg.Done()
			<-startB
			openErr = item.Open(obj)
		}()
		close(startA)
		time.Sleep(time.Millisecond) // let A park on item.mu first
		close(startB)
		time.Sleep(time.Millisecond) // let B park on item.mu
		item.mu.Unlock()
		wg.Wait()

		require.NoError(t, openErr, "reopen racing a grace-period close failed on iteration %d", i)

		// Drop the handle from the successful reopen so the next
		// iteration starts from a closed item.
		require.NoError(t, item.Close(nil))
	}

	// Stop the grace timer left pending by the final close.
	item.mu.Lock()
	if item.graceTimer != nil {
		item.graceTimer.Stop()
	}
	item.mu.Unlock()
}

// Reopening in the grace period after a remote modtime change must
// read the remote data, not zeros from an unfetched recreated file.
func TestItemHandleCachingStaleReopenReadsRemote(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, 10*time.Second)
	ctx := context.Background()

	contents, obj, item := newFile(t, r, c, "existing")

	require.NoError(t, item.Open(obj))
	buf := make([]byte, len(contents))
	n, err := item.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, contents, string(buf[:n]))
	require.NoError(t, item.Close(nil))

	require.NoError(t, obj.SetModTime(ctx, time.Now().Add(time.Hour)))
	obj, err = r.Fremote.NewObject(ctx, "existing")
	require.NoError(t, err)

	require.NoError(t, item.Open(obj))
	defer func() { require.NoError(t, item.Close(nil)) }()

	size, err := item.GetSize()
	require.NoError(t, err)
	assert.Equal(t, int64(len(contents)), size)

	buf = make([]byte, len(contents))
	n, err = item.ReadAt(buf, 0)
	require.NoError(t, err)
	assert.Equal(t, contents, string(buf[:n]))
}

type snapshotHashObject struct {
	fs.Object
	hashType  hash.Type
	hashValue string
}

func (o *snapshotHashObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	if ty == o.hashType && o.hashValue != "" {
		return o.hashValue, nil
	}
	return o.Object.Hash(ctx, ty)
}

type hookUpdateObject struct {
	fs.Object
	beforeUpdate func(ctx context.Context)
}

func (o *hookUpdateObject) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	if o.beforeUpdate != nil {
		o.beforeUpdate(ctx)
	}
	return o.Object.Update(ctx, in, src, options...)
}

type idObject struct {
	fs.Object
	id          string
	removeCalls *atomic.Int32
}

func (o *idObject) ID() string {
	return o.id
}

func (o *idObject) Remove(ctx context.Context) error {
	if o.removeCalls != nil {
		o.removeCalls.Add(1)
	}
	return o.Object.Remove(ctx)
}

type idRemoteFs struct {
	fs.Fs
	mu  sync.Mutex
	ids map[string]string
}

func (f *idRemoteFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	o, err := f.Fs.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	id := f.ids[remote]
	f.mu.Unlock()
	return &idObject{Object: o, id: id}, nil
}

type hookRemoteFs struct {
	fs.Fs
	inplace     bool
	slowModTime bool
	fastHash    bool
	beforePut   func(ctx context.Context, remote string)
	afterPut    func(ctx context.Context, remote string)
}

func (h *hookRemoteFs) Features() *fs.Features {
	f := *h.Fs.Features()
	// Force manual Put so the hook runs even when remote supports server-side copy.
	f.Copy = nil
	if h.inplace {
		f.PartialUploads = false
	}
	if h.slowModTime {
		f.SlowModTime = true
	}
	if h.fastHash {
		f.SlowHash = false
	}
	return &f
}

func (h *hookRemoteFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if h.beforePut != nil {
		h.beforePut(ctx, src.Remote())
	}
	o, err := h.Fs.Put(ctx, in, src, options...)
	if err == nil && o != nil && h.fastHash {
		if ht := h.Fs.Hashes().GetOne(); ht != hash.None {
			if sum, hErr := o.Hash(ctx, ht); hErr == nil && sum != "" {
				o = &snapshotHashObject{Object: o, hashType: ht, hashValue: sum}
			}
		}
	}
	if err == nil && h.afterPut != nil {
		h.afterPut(ctx, src.Remote())
	}
	return o, err
}

func newHookItemTestCache(t *testing.T, ignoreChecksum bool, hook *hookRemoteFs) (*fstest.Run, *Cache) {
	t.Helper()
	r := fstest.NewRun(t)
	hook.Fs = r.Fremote

	ctx, cancel := context.WithCancel(context.Background())
	if ignoreChecksum {
		var ci *fs.ConfigInfo
		ctx, ci = fs.AddConfig(ctx)
		ci.IgnoreChecksum = true
	}

	opt := vfscommon.Opt
	opt.CachePollInterval = 0
	opt.WriteBack = 0
	opt.HandleCaching = 0

	avInfos = nil
	c, err := New(ctx, hook, &opt, addVirtual)
	require.NoError(t, err)

	t.Cleanup(func() {
		cancel()
		err := c.CleanUp()
		require.NoError(t, err)
		assertPathNotExist(t, c.root)
	})

	return r, c
}

func TestItemRenameDuringStore(t *testing.T) {
	for _, ignoreChecksum := range []bool{false, true} {
		name := "Checksum"
		if ignoreChecksum {
			name = "IgnoreChecksum"
		}
		t.Run(name, func(t *testing.T) {
			inPut := make(chan struct{})
			resumePut := make(chan struct{})
			var putCalls atomic.Int32

			hook := &hookRemoteFs{
				beforePut: func(ctx context.Context, remote string) {
					if putCalls.Add(1) == 1 {
						close(inPut)
						<-resumePut
					}
				},
			}
			r, c := newHookItemTestCache(t, ignoreChecksum, hook)
			ctx := context.Background()

			// Seed an existing target file to model an atomic replace (write temp, close, rename over target).
			r.WriteObject(ctx, "target", "old-contents", time.Now())

			item := c.Item("tmp")
			require.NoError(t, item.Open(nil))
			_, err := item.WriteAt([]byte("new-contents"), 0)
			require.NoError(t, err)

			var (
				storedMu  sync.Mutex
				storedObj fs.Object
			)
			storeFn := func(o fs.Object) {
				storedMu.Lock()
				storedObj = o
				storedMu.Unlock()
			}

			closeErrCh := make(chan error, 1)
			go func() {
				closeErrCh <- item.Close(storeFn)
			}()

			<-inPut
			require.NoError(t, c.Rename("tmp", "target", nil))
			close(resumePut)

			require.NoError(t, <-closeErrCh)
			assert.False(t, item.IsDirty())
			assert.Equal(t, "target", item.GetName())

			item.mu.Lock()
			itemObj := item.o
			item.mu.Unlock()
			require.NotNil(t, itemObj)
			assert.Equal(t, "target", itemObj.Remote())

			storedMu.Lock()
			gotStored := storedObj
			storedMu.Unlock()
			require.NotNil(t, gotStored)
			assert.Equal(t, "target", gotStored.Remote())

			checkObject(t, r, "target", "new-contents")
			_, err = r.Fremote.NewObject(ctx, "tmp")
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
		})
	}
}

func TestItemRenameDuringStoreOldNameReused(t *testing.T) {
	t.Run("ReusedInCache", func(t *testing.T) {
		afterFirstPut := make(chan struct{})
		resumeFirstPut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			inplace: true,
			afterPut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(afterFirstPut)
					<-resumeFirstPut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)

		item := c.Item("tmp")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("from-renamed"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		<-afterFirstPut
		require.NoError(t, c.Rename("tmp", "target", nil))

		// Create a new file at the old name with the same byte length so protection
		// relies on cache ownership rather than size differences.
		reused := c.Item("tmp")
		require.NoError(t, reused.Open(nil))
		_, err = reused.WriteAt([]byte("brandnew-tmp"), 0)
		require.NoError(t, err)
		require.NoError(t, reused.Close(nil))

		close(resumeFirstPut)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		checkObject(t, r, "target", "from-renamed")
		checkObject(t, r, "tmp", "brandnew-tmp")
	})

	t.Run("ReusedAfterCacheEviction", func(t *testing.T) {
		afterFirstPut := make(chan struct{})
		resumeFirstPut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			inplace: true,
			afterPut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(afterFirstPut)
					<-resumeFirstPut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)

		item := c.Item("tmp")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("from-renamed"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		<-afterFirstPut
		require.NoError(t, c.Rename("tmp", "target", nil))

		reused := c.Item("tmp")
		require.NoError(t, reused.Open(nil))
		_, err = reused.WriteAt([]byte("brand-new-longer-tmp"), 0)
		require.NoError(t, err)
		require.NoError(t, reused.Close(nil))

		// Evict the reused item from the cache map before the stale upload returns.
		c.mu.Lock()
		delete(c.item, "tmp")
		c.mu.Unlock()

		close(resumeFirstPut)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		checkObject(t, r, "target", "from-renamed")
		checkObject(t, r, "tmp", "brand-new-longer-tmp")
	})

	t.Run("ReusedAfterCacheEvictionSlowModTimeFastHash", func(t *testing.T) {
		afterFirstPut := make(chan struct{})
		resumeFirstPut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			inplace:     true,
			slowModTime: true,
			fastHash:    true,
			afterPut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(afterFirstPut)
					<-resumeFirstPut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)
		if r.Fremote.Hashes().GetOne() == hash.None {
			t.Skip("remote does not support hashes")
		}

		item := c.Item("tmp")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("from-renamed"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		<-afterFirstPut
		require.NoError(t, c.Rename("tmp", "target", nil))

		// Create a replacement with the exact same byte size (12 bytes) on a
		// SlowModTime && !SlowHash remote (like S3), then evict it from the cache
		// map so protection must come from fast hash comparison.
		reused := c.Item("tmp")
		require.NoError(t, reused.Open(nil))
		_, err = reused.WriteAt([]byte("brandnew-tmp"), 0)
		require.NoError(t, err)
		require.NoError(t, reused.Close(nil))

		c.mu.Lock()
		delete(c.item, "tmp")
		c.mu.Unlock()

		close(resumeFirstPut)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		checkObject(t, r, "target", "from-renamed")
		checkObject(t, r, "tmp", "brandnew-tmp")
	})
}

func TestItemRenameDuringStoreChainedAndLimit(t *testing.T) {
	t.Run("Chained", func(t *testing.T) {
		putEntered := make(chan int32)
		resumePut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			beforePut: func(ctx context.Context, remote string) {
				call := putCalls.Add(1)
				if call <= 2 {
					putEntered <- call
					<-resumePut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)
		ctx := context.Background()

		item := c.Item("step0")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("chained-data"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		assert.Equal(t, int32(1), <-putEntered)
		require.NoError(t, c.Rename("step0", "step1", nil))
		resumePut <- struct{}{}

		assert.Equal(t, int32(2), <-putEntered)
		require.NoError(t, c.Rename("step1", "step2", nil))
		resumePut <- struct{}{}

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		assert.Equal(t, "step2", item.GetName())
		checkObject(t, r, "step2", "chained-data")

		for _, old := range []string{"step0", "step1"} {
			_, err = r.Fremote.NewObject(ctx, old)
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
		}
	})

	t.Run("ABA", func(t *testing.T) {
		inPut := make(chan struct{})
		resumePut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			beforePut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(inPut)
					<-resumePut
				}
			},
		}
		r, c := newHookItemTestCache(t, false, hook)
		ctx := context.Background()

		item := c.Item("orig")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("aba-data"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		<-inPut
		require.NoError(t, c.Rename("orig", "mid", nil))
		require.NoError(t, c.Rename("mid", "orig", nil))
		close(resumePut)

		require.NoError(t, <-closeErrCh)
		assert.Equal(t, int32(2), putCalls.Load())
		assert.False(t, item.IsDirty())
		assert.Equal(t, "orig", item.GetName())
		checkObject(t, r, "orig", "aba-data")
		_, err = r.Fremote.NewObject(ctx, "mid")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})

	t.Run("RetryLimit", func(t *testing.T) {
		putEntered := make(chan int32)
		resumePut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			beforePut: func(ctx context.Context, remote string) {
				call := putCalls.Add(1)
				putEntered <- call
				<-resumePut
			},
		}
		r, c := newHookItemTestCache(t, true, hook)
		ctx := context.Background()

		item := c.Item("name-0")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("livelock-guard"), 0)
		require.NoError(t, err)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(nil)
		}()

		for i := range maxStoreRenameRetries + 1 {
			assert.Equal(t, int32(i+1), <-putEntered)
			require.NoError(t, c.Rename(fmt.Sprintf("name-%d", i), fmt.Sprintf("name-%d", i+1), nil))
			resumePut <- struct{}{}
		}

		err = <-closeErrCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "renamed")
		assert.True(t, item.IsDirty())

		for i := range maxStoreRenameRetries + 2 {
			_, err = r.Fremote.NewObject(ctx, fmt.Sprintf("name-%d", i))
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
		}
	})
}

func TestItemRenameDuringStoreCancelled(t *testing.T) {
	afterFirstPut := make(chan struct{})
	resumeFirstPut := make(chan struct{})
	var putCalls atomic.Int32

	hook := &hookRemoteFs{
		inplace: true,
		afterPut: func(ctx context.Context, remote string) {
			if putCalls.Add(1) == 1 {
				close(afterFirstPut)
				<-resumeFirstPut
			}
		},
	}
	r, c := newHookItemTestCache(t, true, hook)
	ctx := context.Background()

	item := c.Item("tmp")
	require.NoError(t, item.Open(nil))
	_, err := item.WriteAt([]byte("cancel-data"), 0)
	require.NoError(t, err)

	// Close the handle cleanly without running sync writeback so we can invoke
	// item.store with a cancellable upload context (as async writeback does).
	item.mu.Lock()
	require.NoError(t, item.fd.Close())
	item.fd = nil
	item.opens = 0
	require.NoError(t, item._save())
	item.mu.Unlock()

	uploadCtx, cancelUpload := context.WithCancel(ctx)
	storeErrCh := make(chan error, 1)
	go func() {
		storeErrCh <- item.store(uploadCtx, nil)
	}()

	<-afterFirstPut
	require.NoError(t, c.Rename("tmp", "target", nil))
	cancelUpload()
	close(resumeFirstPut)

	err = <-storeErrCh
	assert.ErrorIs(t, err, context.Canceled)
	assert.True(t, item.IsDirty())
	_, err = r.Fremote.NewObject(ctx, "tmp")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)

	// Subsequent upload with a live context persists the renamed item cleanly.
	require.NoError(t, item.store(ctx, nil))
	assert.False(t, item.IsDirty())
	checkObject(t, r, "target", "cancel-data")
}

func TestItemRemoveDuringStore(t *testing.T) {
	t.Run("NewFile", func(t *testing.T) {
		inPut := make(chan struct{})
		resumePut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			beforePut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(inPut)
					<-resumePut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)
		ctx := context.Background()

		item := c.Item("ephemeral")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("temp-data"), 0)
		require.NoError(t, err)

		var storeFnCalled atomic.Bool
		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(func(o fs.Object) {
				storeFnCalled.Store(true)
			})
		}()

		<-inPut
		c.Remove("ephemeral")
		close(resumePut)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		assert.False(t, storeFnCalled.Load())
		assertPathNotExist(t, c.toOSPathMeta("ephemeral"))
		_, err = r.Fremote.NewObject(ctx, "ephemeral")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})

	t.Run("ABAThenRemove", func(t *testing.T) {
		inPut := make(chan struct{})
		resumePut := make(chan struct{})
		var putCalls atomic.Int32

		hook := &hookRemoteFs{
			beforePut: func(ctx context.Context, remote string) {
				if putCalls.Add(1) == 1 {
					close(inPut)
					<-resumePut
				}
			},
		}
		r, c := newHookItemTestCache(t, true, hook)
		ctx := context.Background()

		item := c.Item("ephemeral")
		require.NoError(t, item.Open(nil))
		_, err := item.WriteAt([]byte("aba-remove"), 0)
		require.NoError(t, err)

		var storeFnCalled atomic.Bool
		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(func(o fs.Object) {
				storeFnCalled.Store(true)
			})
		}()

		<-inPut
		require.NoError(t, c.Rename("ephemeral", "mid", nil))
		require.NoError(t, c.Rename("mid", "ephemeral", nil))
		c.Remove("ephemeral")
		close(resumePut)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		assert.False(t, storeFnCalled.Load())
		_, err = r.Fremote.NewObject(ctx, "ephemeral")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
		_, err = r.Fremote.NewObject(ctx, "mid")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})

	t.Run("ExistingFile", func(t *testing.T) {
		inUpdate := make(chan struct{})
		resumeUpdate := make(chan struct{})

		hook := &hookRemoteFs{inplace: true}
		r, c := newHookItemTestCache(t, true, hook)
		ctx := context.Background()

		r.WriteObject(ctx, "existing", "initial-data", time.Now())
		obj, err := r.Fremote.NewObject(ctx, "existing")
		require.NoError(t, err)

		hookObj := &hookUpdateObject{
			Object: obj,
			beforeUpdate: func(ctx context.Context) {
				close(inUpdate)
				<-resumeUpdate
			},
		}

		item := c.Item("existing")
		require.NoError(t, item.Open(hookObj))
		_, err = item.WriteAt([]byte("updated-data"), 0)
		require.NoError(t, err)

		var storeFnCalled atomic.Bool
		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- item.Close(func(o fs.Object) {
				storeFnCalled.Store(true)
			})
		}()

		<-inUpdate
		c.Remove("existing")
		close(resumeUpdate)

		require.NoError(t, <-closeErrCh)
		assert.False(t, item.IsDirty())
		assert.False(t, storeFnCalled.Load())
		// Existing remote object is kept so File.Remove can delete f.o without ErrorObjectNotFound.
		_, err = r.Fremote.NewObject(ctx, "existing")
		assert.NoError(t, err)
	})
}

func TestItemRenameDuringStoreIDer(t *testing.T) {
	ctx := context.Background()

	t.Run("SameRemoteObject", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "a", "alpha", time.Now())
		r.WriteObject(ctx, "b", "bravo", time.Now())
		objA, err := r.Fremote.NewObject(ctx, "a")
		require.NoError(t, err)
		objB, err := r.Fremote.NewObject(ctx, "b")
		require.NoError(t, err)

		assert.False(t, sameRemoteObject(nil, objA))
		assert.False(t, sameRemoteObject(objA, nil))

		// Same non-empty ID with different remote paths -> same object (in-place move).
		assert.True(t, sameRemoteObject(&idObject{Object: objA, id: "id-1"}, &idObject{Object: objB, id: "id-1"}))
		// Different non-empty IDs with the same remote path -> distinct objects (duplicate-name remote).
		assert.False(t, sameRemoteObject(&idObject{Object: objA, id: "id-1"}, &idObject{Object: objA, id: "id-2"}))
		// Empty ID falls back to remote path comparison.
		assert.True(t, sameRemoteObject(&idObject{Object: objA, id: ""}, &idObject{Object: objA, id: "id-2"}))
		assert.False(t, sameRemoteObject(&idObject{Object: objA, id: ""}, &idObject{Object: objB, id: ""}))
	})

	t.Run("SameIDInPlaceMovePreserved", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "tmp", "moved-payload", time.Now())
		r.WriteObject(ctx, "target", "moved-payload", time.Now())

		idFs := &idRemoteFs{Fs: r.Fremote, ids: map[string]string{"tmp": "id-1", "target": "id-1"}}
		opt := vfscommon.Opt
		opt.CachePollInterval = 0
		opt.WriteBack = 0
		opt.HandleCaching = 0
		c, err := New(ctx, idFs, &opt, addVirtual)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.CleanUp()) })

		rawTmp, err := r.Fremote.NewObject(ctx, "tmp")
		require.NoError(t, err)
		rawTarget, err := r.Fremote.NewObject(ctx, "target")
		require.NoError(t, err)

		var removeCalls atomic.Int32
		staleObj := &idObject{Object: rawTmp, id: "id-1", removeCalls: &removeCalls}
		curObj := &idObject{Object: rawTarget, id: "id-1"}

		item := c.Item("target")
		item.removeStaleUpload(ctx, "tmp", staleObj, curObj)

		assert.Equal(t, int32(0), removeCalls.Load())
		checkObject(t, r, "tmp", "moved-payload")
	})

	t.Run("DifferentIDReplacementProtected", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "tmp", "same-size-val", time.Now())
		r.WriteObject(ctx, "target", "target-data", time.Now())

		// Remote reports a different ID at "tmp" even though size, modtime, and
		// content match the stale upload, modeling a new object replacing the path.
		idFs := &idRemoteFs{Fs: r.Fremote, ids: map[string]string{"tmp": "id-new"}}
		opt := vfscommon.Opt
		opt.CachePollInterval = 0
		opt.WriteBack = 0
		opt.HandleCaching = 0
		c, err := New(ctx, idFs, &opt, addVirtual)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.CleanUp()) })

		rawTmp, err := r.Fremote.NewObject(ctx, "tmp")
		require.NoError(t, err)
		rawTarget, err := r.Fremote.NewObject(ctx, "target")
		require.NoError(t, err)

		var removeCalls atomic.Int32
		staleObj := &idObject{Object: rawTmp, id: "id-old", removeCalls: &removeCalls}
		curObj := &idObject{Object: rawTarget, id: "id-target"}

		item := c.Item("target")
		item.removeStaleUpload(ctx, "tmp", staleObj, curObj)

		assert.Equal(t, int32(0), removeCalls.Load())
		checkObject(t, r, "tmp", "same-size-val")
	})

	t.Run("SameIDStaleRemoved", func(t *testing.T) {
		r := fstest.NewRun(t)
		r.WriteObject(ctx, "tmp", "stale-payload", time.Now())
		r.WriteObject(ctx, "target", "target-data", time.Now())

		idFs := &idRemoteFs{Fs: r.Fremote, ids: map[string]string{"tmp": "id-stale"}}
		opt := vfscommon.Opt
		opt.CachePollInterval = 0
		opt.WriteBack = 0
		opt.HandleCaching = 0
		c, err := New(ctx, idFs, &opt, addVirtual)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.CleanUp()) })

		rawTmp, err := r.Fremote.NewObject(ctx, "tmp")
		require.NoError(t, err)
		rawTarget, err := r.Fremote.NewObject(ctx, "target")
		require.NoError(t, err)

		var removeCalls atomic.Int32
		staleObj := &idObject{Object: rawTmp, id: "id-stale", removeCalls: &removeCalls}
		curObj := &idObject{Object: rawTarget, id: "id-target"}

		item := c.Item("target")
		item.removeStaleUpload(ctx, "tmp", staleObj, curObj)

		assert.Equal(t, int32(1), removeCalls.Load())
		_, err = r.Fremote.NewObject(ctx, "tmp")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})
}

func TestItemRenameDuringStoreInStoreFn(t *testing.T) {
	r, c := newItemTestCache(t)
	ctx := context.Background()

	item := c.Item("tmp")
	require.NoError(t, item.Open(nil))
	_, err := item.WriteAt([]byte("storefn-data"), 0)
	require.NoError(t, err)

	var (
		calls     int
		storedObj fs.Object
	)
	storeFn := func(o fs.Object) {
		calls++
		if calls == 1 {
			require.NoError(t, c.Rename("tmp", "target", nil))
		}
		storedObj = o
	}

	require.NoError(t, item.Close(storeFn))
	assert.Equal(t, 2, calls)
	assert.False(t, item.IsDirty())
	assert.Equal(t, "target", item.GetName())
	require.NotNil(t, storedObj)
	assert.Equal(t, "target", storedObj.Remote())

	checkObject(t, r, "target", "storefn-data")
	_, err = r.Fremote.NewObject(ctx, "tmp")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
}
