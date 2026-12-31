// Internal tests for operations

package operations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSizeDiffers(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	when := time.Now()
	for _, test := range []struct {
		ignoreSize bool
		srcSize    int64
		dstSize    int64
		want       bool
	}{
		{false, 0, 0, false},
		{false, 1, 2, true},
		{false, 1, -1, false},
		{false, -1, 1, false},
		{true, 0, 0, false},
		{true, 1, 2, false},
		{true, 1, -1, false},
		{true, -1, 1, false},
	} {
		src := object.NewStaticObjectInfo("a", when, test.srcSize, true, nil, nil)
		dst := object.NewStaticObjectInfo("a", when, test.dstSize, true, nil, nil)
		oldIgnoreSize := ci.IgnoreSize
		ci.IgnoreSize = test.ignoreSize
		got := sizeDiffers(ctx, src, dst)
		ci.IgnoreSize = oldIgnoreSize
		assert.Equal(t, test.want, got, fmt.Sprintf("ignoreSize=%v, srcSize=%v, dstSize=%v", test.ignoreSize, test.srcSize, test.dstSize))
	}
}

// objectWithID is a test object with an ID
type objectWithID struct {
	fs.Object
	id string
}

// ID returns the ID of the object
func (o objectWithID) ID() string {
	return o.id
}

func TestDedupeDeleteIdenticalKeepsObjectsWithoutID(t *testing.T) {
	ctx := context.Background()
	when := time.Now()
	isOne := []byte("This is one")

	// Objects which don't implement fs.IDer must still be considered
	// for deduplication. Dropping them makes dedupe silently do
	// nothing on duplicate-capable backends which have no IDs.
	noID := []fs.Object{
		object.NewMemoryObject("one", when, isOne),
		object.NewMemoryObject("one", when, isOne),
	}
	assert.Len(t, dedupeDeleteIdentical(ctx, hash.None, "one", noID), 2)

	// Objects with the same ID are the same file, so must still be
	// ignored as deleting them would lose data.
	sameID := []fs.Object{
		objectWithID{Object: object.NewMemoryObject("one", when, isOne), id: "same"},
		objectWithID{Object: object.NewMemoryObject("one", when, isOne), id: "same"},
	}
	assert.Len(t, dedupeDeleteIdentical(ctx, hash.None, "one", sameID), 0)
}

func TestDedupeDirsMapIncrement(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		dm := dedupeDirsMap{}
		dm.increment("")
		assert.Empty(t, dm)
	})

	t.Run("hierarchy", func(t *testing.T) {
		dm := dedupeDirsMap{
			"A": {parent: ""},
			"B": {parent: "A"},
			"C": {parent: "B"},
		}
		dm.increment("C")
		assert.Equal(t, 1, dm["A"].count)
		assert.Equal(t, 1, dm["B"].count)
		assert.Equal(t, 1, dm["C"].count)
	})

	t.Run("shared ancestor", func(t *testing.T) {
		dm := dedupeDirsMap{
			"A": {parent: ""},
			"B": {parent: "A"},
			"C": {parent: "A"},
		}
		dm.increment("B")
		dm.increment("C")
		assert.Equal(t, 2, dm["A"].count)
		assert.Equal(t, 1, dm["B"].count)
		assert.Equal(t, 1, dm["C"].count)
	})

	t.Run("self cycle", func(t *testing.T) {
		dm := dedupeDirsMap{
			"A": {parent: "A"},
		}
		dm.increment("A")
		assert.Equal(t, 1, dm["A"].count)
	})

	t.Run("mutual cycle", func(t *testing.T) {
		dm := dedupeDirsMap{
			"A": {parent: "B"},
			"B": {parent: "A"},
		}
		dm.increment("A")
		assert.Equal(t, 1, dm["A"].count)
		assert.Equal(t, 1, dm["B"].count)

		dm.increment("A")
		assert.Equal(t, 2, dm["A"].count)
		assert.Equal(t, 2, dm["B"].count)
	})

	t.Run("cycle with prefix", func(t *testing.T) {
		dm := dedupeDirsMap{
			"D": {parent: "C"},
			"C": {parent: "A"},
			"A": {parent: "B"},
			"B": {parent: "A"},
		}
		dm.increment("D")
		assert.Equal(t, 1, dm["D"].count)
		assert.Equal(t, 1, dm["C"].count)
		assert.Equal(t, 1, dm["A"].count)
		assert.Equal(t, 1, dm["B"].count)
	})
}

func TestDedupeFindDuplicateDirsParentCycle(t *testing.T) {
	ctx := context.Background()
	f, err := mockfs.NewFs(ctx, "mock", "", nil)
	require.NoError(t, err)
	f.Features().ListR = func(ctx context.Context, dir string, callback fs.ListRCallback) error {
		return callback(fs.DirEntries{
			fs.NewDir("dup", time.Time{}).SetID("idA").SetParentID("idB"),
			fs.NewDir("dup", time.Time{}).SetID("idB").SetParentID("idA"),
			fs.NewDir("self", time.Time{}).SetID("idSelf").SetParentID("idSelf"),
		})
	}

	dupes, err := dedupeFindDuplicateDirs(ctx, f)
	require.NoError(t, err)
	require.Len(t, dupes, 1)
	require.Len(t, dupes[0], 2)
}

func TestDirTransferEntry(t *testing.T) {
	ctx := context.Background()
	f, err := mockfs.NewFs(ctx, "mock", "", nil)
	require.NoError(t, err)
	dst := fs.NewDir("existing dir", time.Time{})
	root := fs.NewDir("", time.Time{})

	for _, test := range []struct {
		dst  fs.Directory
		dir  string
		want string
	}{
		{nil, "new dir", "new dir"},
		{nil, "", fmt.Sprint(f)},
		{dst, "ignored", "existing dir"},
		{root, "", fmt.Sprint(f)},
	} {
		got := dirTransferEntry(f, test.dst, test.dir)
		assert.Equal(t, test.want, got.Remote(), fmt.Sprintf("dst=%v, dir=%q", test.dst, test.dir))
	}
}
