//go:build !plan9 && !js

package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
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
		// a negative age makes listings from the database always cold
		opt: Options{InfoAge: fs.Duration(-time.Hour)},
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

func TestReceiveChangeNotifyEscaping(t *testing.T) {
	for _, root := range []string{"", "root/dir"} {
		f, _ := newConfinedFs(t, root)
		var notified []string
		f.ChangeNotify(t.Context(), func(remote string, entryType fs.EntryType) {
			notified = append(notified, remote)
		}, nil)
		// the first escapes to a path which is shorter than the root
		for _, remote := range []string{"../x", "../../../x", ".."} {
			f.receiveChangeNotify(remote, fs.EntryObject)
			f.receiveChangeNotify(remote, fs.EntryDirectory)
			assert.False(t, f.isNotifiedRemote(remote))
		}
		f.receiveChangeNotify("ok", fs.EntryObject)
		assert.Equal(t, []string{"ok"}, notified)
		assert.True(t, f.isNotifiedRemote("ok"))
	}
}

func TestCleanRootFromPath(t *testing.T) {
	f, _ := newConfinedFs(t, "root/dir")
	for _, test := range []struct{ in, want string }{
		{"root/dir", ""},
		{"root/dir/file", "file"},
		{"root/dir/sub/file", "sub/file"},
		{"root/dirx/file", "../root/dirx/file"},
		{"root/x", "../root/x"},
		{"../x", "../../x"},
	} {
		assert.Equal(t, test.want, f.cleanRootFromPath(test.in), test.in)
	}
}

// escapingFs lists entries in its root
type escapingFs struct {
	fs.Fs
	entries  fs.DirEntries
	features fs.Features
}

func (f *escapingFs) Features() *fs.Features { return &f.features }

func (f *escapingFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	return append(fs.DirEntries(nil), f.entries...), nil
}

func (f *escapingFs) ListR(ctx context.Context, dir string, callback fs.ListRCallback) error {
	entries, _ := f.List(ctx, dir)
	return callback(entries)
}

func TestListEscaping(t *testing.T) {
	ctx := t.Context()
	for _, root := range []string{"", "root/dir"} {
		f, sentinel := newConfinedFs(t, root)
		wrapped := &escapingFs{Fs: f.Fs}
		wrapped.features.ListR = wrapped.ListR
		f.Fs = wrapped

		newEntries := func() fs.DirEntries {
			return fs.DirEntries{
				mockobject.New("../x"),
				mockobject.New("../../../x"),
				fs.NewDir("../y", time.Now()),
				fs.NewDir("../../../y", time.Now()),
				mockobject.New("ok"),
			}
		}
		remotes := func(entries fs.DirEntries) (remotes []string) {
			for _, entry := range entries {
				remotes = append(remotes, entry.Remote())
			}
			return remotes
		}

		// The second listing is a cold one which removes the cached
		// entries no longer in the source
		wrapped.entries = newEntries()
		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		assert.Equal(t, []string{"ok"}, remotes(entries))
		wrapped.entries = nil
		entries, err = f.List(ctx, "")
		require.NoError(t, err)
		assert.Empty(t, entries)
		assert.FileExists(t, sentinel)

		wrapped.entries = newEntries()
		var got []string
		require.NoError(t, f.ListR(ctx, "", func(entries fs.DirEntries) error {
			got = append(got, remotes(entries)...)
			return nil
		}))
		assert.Equal(t, []string{"ok"}, got)
		assert.False(t, f.cache.HasEntry("../x"))
		assert.FileExists(t, sentinel)
	}
}

// TestListWarmEscaping checks that escaping entries in the database aren't
// returned from a warm listing.
func TestListWarmEscaping(t *testing.T) {
	for _, root := range []string{"", "root/dir"} {
		f, _ := newConfinedFs(t, root)
		f.opt.InfoAge = fs.Duration(time.Hour)
		require.NoError(t, f.cache.AddDir(NewDirectory(f, "")))
		require.NoError(t, f.cache.AddObject(NewObject(f, "ok")))
		// store objects outside the root in the bucket for the root
		for _, dir := range []string{"..", "root", "root/dirx"} {
			if root == "" && dir != ".." {
				continue
			}
			key := fmt.Sprintf("entry-%s", path.Base(dir))
			require.NoError(t, f.cache.db.Update(func(tx *bolt.Tx) error {
				enc, err := json.Marshal(&Object{Dir: dir, Name: "x"})
				if err != nil {
					return err
				}
				return f.cache.getBucket(root, false, tx).Put([]byte(key), enc)
			}))
		}
		entries, err := f.List(t.Context(), "")
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "ok", entries[0].Remote())
	}
}

// TestListDeletes checks that entries in the database which are no longer in
// the source can't remove anything outside the data directory.
func TestListDeletes(t *testing.T) {
	f, sentinel := newConfinedFs(t, "")
	require.NoError(t, f.cache.AddObject(&Object{CacheFs: f, Dir: "..", Name: "outside"}))
	require.NoError(t, f.cache.AddDir(NewDirectory(f, "")))
	_, err := f.List(t.Context(), "")
	require.NoError(t, err)
	assert.FileExists(t, sentinel)
}
