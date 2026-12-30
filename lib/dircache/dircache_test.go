package dircache

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPut(t *testing.T) {
	for _, test := range []struct {
		name, oldPath, oldID, path, id string
	}{
		{"replace ID", "a", "1", "a", "2"},
		{"replace path", "a", "1", "b", "1"},
		{"same pair", "a", "1", "a", "1"},
		{"empty path", "", "1", "b", "1"},
		{"empty ID", "a", "", "a", "2"},
		{"empty pair", "", "", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			dc := New("", "root", nil)
			dc.Flush()
			dc.Put(test.oldPath, test.oldID)
			dc.Put(test.path, test.id)
			assert.Equal(t, map[string]string{test.path: test.id}, dc.cache)
			assert.Equal(t, map[string]string{test.id: test.path}, dc.invCache)
		})
	}
}

func TestPutCollision(t *testing.T) {
	dc := New("", "root", nil)
	dc.Put("a", "1")
	dc.Put("b", "2")
	dc.Put("a", "2")
	assert.Equal(t, map[string]string{"": "root", "a": "2"}, dc.cache)
	assert.Equal(t, map[string]string{"root": "", "2": "a"}, dc.invCache)
}

func TestPutAliases(t *testing.T) {
	dc := NewWithAliases("", "root", nil)
	dc.Put("a/child", "1")
	dc.Put("b/child", "1")
	id, ok := dc.Get("a/child")
	assert.True(t, ok)
	assert.Equal(t, "1", id)
	dc.FlushDir("a")
	path, ok := dc.GetInv("1")
	assert.True(t, ok)
	assert.Equal(t, "b/child", path)
}

func TestAliasFallback(t *testing.T) {
	dc := NewWithAliases("", "root", nil)
	dc.Put("a", "1")
	assert.Nil(t, dc.aliases)
	dc.Put("b/child", "1")
	dc.Put("c", "1")
	dc.Put("b/child", "1")

	check := func(id, want string) {
		t.Helper()
		path, ok := dc.GetInv(id)
		assert.True(t, ok)
		assert.Equal(t, want, path)
	}
	check("1", "b/child")
	dc.FlushDir("b")
	check("1", "c")
	dc.Put("c", "2")
	check("1", "a")
	check("2", "c")
	assert.Empty(t, dc.aliases)
	dc.FlushDir("a")
	_, ok := dc.GetInv("1")
	assert.False(t, ok)

	dc.Put("d", "2")
	dc.Flush()
	assert.Nil(t, dc.aliases)
}
