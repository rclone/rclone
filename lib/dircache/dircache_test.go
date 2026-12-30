package dircache

import (
	"testing"

	
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPutRemapsPathToNewID(t *testing.T) {
	dc := New("", "", nil)
	dc.Put("a/b", "ID1")
	dc.Put("a/b", "ID2")

	id, ok := dc.Get("a/b")
	require.True(t, ok)
	assert.Equal(t, "ID2", id)

	_, ok = dc.GetInv("ID1")
	assert.False(t, ok, "stale inverse entry for the old ID should be removed")

	path, ok := dc.GetInv("ID2")
	require.True(t, ok)
	assert.Equal(t, "a/b", path)
}

func TestPutRemapsIDToNewPath(t *testing.T) {
	dc := New("", "", nil)
	dc.Put("a/b", "ID1")
	dc.Put("x/y", "ID1")

	_, ok := dc.Get("a/b")
	assert.False(t, ok, "stale forward entry for the old path should be removed")

	id, ok := dc.Get("x/y")
	require.True(t, ok)
	assert.Equal(t, "ID1", id)
}

func TestPutSamePairTwice(t *testing.T) {
	dc := New("", "", nil)
	dc.Put("a/b", "ID1")
	dc.Put("a/b", "ID1")

	id, ok := dc.Get("a/b")
	require.True(t, ok)
	assert.Equal(t, "ID1", id)
	path, ok := dc.GetInv("ID1")
	require.True(t, ok)
	assert.Equal(t, "a/b", path)
}

func TestSetRootIDAliasKeepsOldRootIDResolving(t *testing.T) {
	dc := New("", "", nil)
	dc.Put("", "OLDROOT")
	dc.rootID = "OLDROOT"
	dc.SetRootIDAlias("NEWROOT")

	id, ok := dc.Get("")
	require.True(t, ok)
	assert.Equal(t, "NEWROOT", id)

	path, ok := dc.GetInv("NEWROOT")
	require.True(t, ok)
	assert.Equal(t, "", path)

	path, ok = dc.GetInv("OLDROOT")
	require.True(t, ok, "the old root ID is an alias and should still resolve to the root")
	assert.Equal(t, "", path)
}
