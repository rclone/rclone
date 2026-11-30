//go:build !plan9 && !js

package cache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// newConfinedFs returns an Fs rooted at root, whose cache is in a
// temporary directory, and a file outside of the cache data directory.
func newConfinedFs(t *testing.T, root string) (f *Fs, sentinel string) {
	dir := t.TempDir()
	b, err := newPersistent(filepath.Join(dir, "test.db"), filepath.Join(dir, "data"), &Features{DbWaitTime: time.Second})
	require.NoError(t, err)
	t.Cleanup(b.Close)
	wrapped, err := mockfs.NewFs(t.Context(), "mock", root, nil)
	require.NoError(t, err)
	f = &Fs{
		Fs:              wrapped,
		name:            "test",
		root:            root,
		cache:           b,
		notifiedRemotes: make(map[string]bool),
	}
	sentinel = filepath.Join(dir, "outside", "0")
	require.NoError(t, os.MkdirAll(filepath.Dir(sentinel), 0700))
	require.NoError(t, os.WriteFile(sentinel, []byte("precious"), 0600))
	return f, sentinel
}

func TestPersistentConfined(t *testing.T) {
	// as unmarshalled from the database
	newEscaping := func(f *Fs) *Object {
		return &Object{CacheFs: f, Dir: "..", Name: "outside"}
	}
	// make the buckets so that operations on escaping paths get as far as the disk
	addBuckets := func(t *testing.T, f *Fs) {
		require.NoError(t, f.cache.AddObject(newEscaping(f)))
	}

	for _, test := range []struct {
		name string
		fn   func(t *testing.T, f *Fs)
	}{
		{"ExpireObject", func(t *testing.T, f *Fs) {
			_ = f.cache.ExpireObject(newEscaping(f), true)
		}},
		{"RemoveObject", func(t *testing.T, f *Fs) {
			_ = f.cache.RemoveObject("../outside")
		}},
		{"RemoveDir", func(t *testing.T, f *Fs) {
			_ = f.cache.RemoveDir("../outside")
		}},
		{"RemoveDirParent", func(t *testing.T, f *Fs) {
			_ = f.cache.RemoveDir("..")
		}},
		{"AddChunk", func(t *testing.T, f *Fs) {
			assert.NoError(t, f.cache.AddChunk("../outside", []byte("evil"), 0))
			data, err := f.cache.GetChunk(newEscaping(f), 0)
			assert.NoError(t, err)
			assert.Equal(t, "evil", string(data))
		}},
		{"AddChunkNewDir", func(t *testing.T, f *Fs) {
			assert.NoError(t, f.cache.AddChunk("../new", []byte("evil"), 0))
			assert.NoDirExists(t, filepath.Join(f.cache.dataPath, "..", "new"))
		}},
		{"HasChunk", func(t *testing.T, f *Fs) {
			assert.False(t, f.cache.HasChunk(newEscaping(f), 0))
		}},
		{"GetChunk", func(t *testing.T, f *Fs) {
			_, err := f.cache.GetChunk(newEscaping(f), 0)
			assert.Error(t, err)
		}},
		{"CleanChunksBySize", func(t *testing.T, f *Fs) {
			require.NoError(t, f.cache.AddChunk("inside", []byte("chunk"), 0))
			addChunkInfo(t, f.cache, chunkInfo{Path: "../outside", Offset: 0, Size: 1})
			f.cache.CleanChunksBySize(0)
			// the entries are dropped from the database and the valid chunk is removed
			stats, err := f.cache.Stats()
			require.NoError(t, err)
			assert.Equal(t, 0, stats["data"]["total-chunks"])
			assert.NoFileExists(t, filepath.Join(f.cache.dataPath, "inside", "0"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, sentinel := newConfinedFs(t, "")
			addBuckets(t, f)
			test.fn(t, f)
			data, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			assert.Equal(t, "precious", string(data))
		})
	}
}

// addChunkInfo adds ci to the chunk timestamps in b
func addChunkInfo(t *testing.T, b *Persistent, ci chunkInfo) {
	enc, err := json.Marshal(ci)
	require.NoError(t, err)
	require.NoError(t, b.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(DataTsBucket)).Put(itob(1), enc)
	}))
}

func TestPersistentChunks(t *testing.T) {
	f, _ := newConfinedFs(t, "")
	for _, remote := range []string{"file", "dir/file", "..file", "/file", "/../file", "../shared/file", "../../file"} {
		co := &Object{CacheFs: f, Name: remote}
		require.NoError(t, f.cache.AddObject(co), remote)
		require.NoError(t, f.cache.AddChunk(co.abs(), []byte("chunk"), 0), remote)
		assert.True(t, f.cache.HasChunk(co, 0), remote)
		data, err := f.cache.GetChunk(co, 0)
		require.NoError(t, err, remote)
		assert.Equal(t, "chunk", string(data), remote)
		require.NoError(t, f.cache.ExpireObject(co, true), remote)
		assert.False(t, f.cache.HasChunk(co, 0), remote)
	}

	// Paths above the root are distinct from those below it
	require.NoError(t, f.cache.AddChunk("shared/file", []byte("below"), 0))
	require.NoError(t, f.cache.AddChunk("../shared/file", []byte("above"), 0))
	data, err := f.cache.GetChunk(&Object{CacheFs: f, Name: "shared/file"}, 0)
	require.NoError(t, err)
	assert.Equal(t, "below", string(data))

	// Removing the root removes everything in the cache
	require.NoError(t, f.cache.AddChunk("file", []byte("chunk"), 0))
	require.NoError(t, f.cache.RemoveDir(""))
	assert.NoFileExists(t, filepath.Join(f.cache.dataPath, "file", "0"))
	assert.DirExists(t, f.cache.dataPath)
}

func TestReceiveChangeNotifyConfined(t *testing.T) {
	f, sentinel := newConfinedFs(t, "")
	f.receiveChangeNotify("../outside", fs.EntryObject)
	assert.FileExists(t, sentinel)
}
