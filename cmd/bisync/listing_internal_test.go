package bisync

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileListPut(t *testing.T) {
	old := time.Date(2026, 9, 29, 12, 0, 1, 555555555, time.UTC)
	for _, test := range []struct {
		name    string
		modtime time.Time
	}{
		{"slightly older", old.Add(-124 * time.Microsecond)},
		{"slightly newer", old.Add(124 * time.Microsecond)},
		{"same second, truncated", old.Truncate(time.Second)},
		{"same second, rounded up", old.Round(time.Second)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ls := newFileList()
			ls.put("file", 1, old, "", "-", "-")
			ls.put("file", 2, test.modtime, "", "-", "-")
			assert.True(t, test.modtime.Equal(ls.getTime("file")), "got %v, want %v", ls.getTime("file"), test.modtime)
			assert.EqualValues(t, 2, ls.getSize("file"))
		})
	}
}

// Test a file whose new version is less than a second older than the old one
func TestBisyncCloseModtimes(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping test on non local remote")
	}
	ctx := context.Background()
	unchanged := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	newRun := func(t *testing.T) (path1, path2 string, run func(resync bool) error) {
		// t.TempDir includes the test name, which makes the listing names too long
		dir, err := os.MkdirTemp("", "bisync")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		path1, path2 = filepath.Join(dir, "path1"), filepath.Join(dir, "path2")
		workdir := filepath.Join(dir, "workdir")
		for _, path := range []string{path1, path2} {
			require.NoError(t, os.Mkdir(path, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(path, "file1.txt"), []byte("unchanged"), 0o644))
			require.NoError(t, os.Chtimes(filepath.Join(path, "file1.txt"), unchanged, unchanged))
		}
		run = func(resync bool) error {
			f1, err := fs.NewFs(ctx, path1)
			require.NoError(t, err)
			f2, err := fs.NewFs(ctx, path2)
			require.NoError(t, err)
			return Bisync(ctx, f1, f2, &Options{Workdir: workdir, Resync: resync, CheckSync: CheckSyncTrue, MaxDelete: DefaultMaxDelete})
		}
		return path1, path2, run
	}
	writeFile := func(t *testing.T, path, content string, modtime time.Time) {
		file := filepath.Join(path, "file0.txt")
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
		require.NoError(t, os.Chtimes(file, modtime, modtime))
	}
	// listingTime returns the modtime recorded for file0.txt in the listing for path (1 or 2)
	listingTime := func(t *testing.T, path1 string, path int) time.Time {
		listings, err := filepath.Glob(filepath.Join(filepath.Dir(path1), "workdir", "*.path"+string(rune('0'+path))+".lst"))
		require.NoError(t, err)
		require.Len(t, listings, 1)
		data, err := os.ReadFile(listings[0])
		require.NoError(t, err)
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.HasSuffix(line, `"file0.txt"`) {
				fields := strings.Fields(line)
				modtime, err := time.Parse(timeFormat, fields[4])
				require.NoError(t, err)
				return modtime
			}
		}
		t.Fatal("file0.txt not in listing")
		return time.Time{}
	}
	// fileTime returns file0.txt's modtime as the filesystem stored it (Windows keeps 100ns)
	fileTime := func(t *testing.T, path string) time.Time {
		info, err := os.Stat(filepath.Join(path, "file0.txt"))
		require.NoError(t, err)
		return info.ModTime()
	}
	modtime := time.Date(2026, 9, 29, 12, 0, 1, 555555555, time.UTC)

	t.Run("resync", func(t *testing.T) {
		path1, path2, run := newRun(t)
		writeFile(t, path1, "path1", modtime)
		writeFile(t, path2, "path2, newer", modtime.Add(124*time.Microsecond))
		require.NoError(t, run(true))
		assert.True(t, fileTime(t, path2).Equal(listingTime(t, path1, 2)), "Path2 listing has %v, file has %v", listingTime(t, path1, 2), fileTime(t, path2))
	})

	t.Run("older edit", func(t *testing.T) {
		path1, path2, run := newRun(t)
		writeFile(t, path1, "original", modtime)
		require.NoError(t, run(true))
		writeFile(t, path1, "edited", modtime.Add(-200*time.Microsecond))
		require.NoError(t, run(false))
		assert.True(t, fileTime(t, path1).Equal(listingTime(t, path1, 1)), "Path1 listing has %v, file has %v", listingTime(t, path1, 1), fileTime(t, path1))
		assert.True(t, fileTime(t, path2).Equal(listingTime(t, path1, 2)), "Path2 listing has %v, file has %v", listingTime(t, path1, 2), fileTime(t, path2))
	})
}

type hashRestrictedFs struct {
	fs.Fs
	name   string
	hashes hash.Set
}

func (f *hashRestrictedFs) Name() string {
	return f.name
}

func (f *hashRestrictedFs) Hashes() hash.Set {
	return f.hashes
}

func (f *hashRestrictedFs) Features() *fs.Features {
	ft := *f.Fs.Features()
	ft.ListR = nil
	ft.Copy = nil
	ft.Move = nil
	ft.DirMove = nil
	ft.PutStream = nil
	ft.PutUnchecked = nil
	return &ft
}

func (f *hashRestrictedFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	obj, err := f.Fs.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	return &hashRestrictedObject{Object: obj, fs: f}, nil
}

func (f *hashRestrictedFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := f.Fs.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	for i, e := range entries {
		if obj, ok := e.(fs.Object); ok {
			entries[i] = &hashRestrictedObject{Object: obj, fs: f}
		}
	}
	return entries, nil
}

func (f *hashRestrictedFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	obj, err := f.Fs.Put(ctx, in, src, options...)
	if err != nil {
		return nil, err
	}
	return &hashRestrictedObject{Object: obj, fs: f}, nil
}

type hashRestrictedObject struct {
	fs.Object
	fs *hashRestrictedFs
}

func (o *hashRestrictedObject) Fs() fs.Info {
	return o.fs
}

func (o *hashRestrictedObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	if !o.fs.hashes.Contains(ty) {
		return "", hash.ErrUnsupported
	}
	return o.Object.Hash(ctx, ty)
}

func TestBisyncDifferentHashTypes(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping test on non local remote")
	}
	ctx := context.Background()

	newSetup := func(t *testing.T) (path1, path2, workdir string, run func(resync, dryRun bool) error) {
		dir, err := os.MkdirTemp("", "bisync-hash")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		path1, path2 = filepath.Join(dir, "path1"), filepath.Join(dir, "path2")
		workdir = filepath.Join(dir, "workdir")
		require.NoError(t, os.Mkdir(path1, 0o755))
		require.NoError(t, os.Mkdir(path2, 0o755))
		run = func(resync, dryRun bool) error {
			runCtx, ci := fs.AddConfig(ctx)
			ci.DryRun = dryRun
			raw1, err := fs.NewFs(runCtx, path1)
			require.NoError(t, err)
			raw2, err := fs.NewFs(runCtx, path2)
			require.NoError(t, err)
			f1 := &hashRestrictedFs{Fs: raw1, name: "path1_sha1", hashes: hash.NewHashSet(hash.SHA1)}
			f2 := &hashRestrictedFs{Fs: raw2, name: "path2_md5", hashes: hash.NewHashSet(hash.MD5)}
			return Bisync(runCtx, f1, f2, &Options{
				Workdir:     workdir,
				CompareFlag: "size,checksum",
				Resync:      resync,
				DryRun:      dryRun,
				CheckSync:   CheckSyncTrue,
				MaxDelete:   DefaultMaxDelete,
			})
		}
		return path1, path2, workdir, run
	}

	listingHashes := func(t *testing.T, workdir string, path int) map[string]string {
		listings, err := filepath.Glob(filepath.Join(workdir, "*.path"+string(rune('0'+path))+".lst"))
		require.NoError(t, err)
		require.Len(t, listings, 1)
		data, err := os.ReadFile(listings[0])
		require.NoError(t, err)
		got := map[string]string{}
		for line := range strings.SplitSeq(string(data), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			match := lineRegex.FindStringSubmatch(line)
			require.NotNil(t, match, "unexpected listing line: %q", line)
			name := strings.Trim(match[6], `"`)
			got[name] = match[3]
		}
		return got
	}

	writeFile := func(t *testing.T, dir, name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	t.Run("resync and unchanged run", func(t *testing.T) {
		path1, path2, workdir, run := newSetup(t)
		writeFile(t, path1, "test_1.txt", "alpha")
		writeFile(t, path1, "test_2.txt", "beta")
		writeFile(t, path1, "test_3.txt", "gamma")
		writeFile(t, path2, "test_4.txt", "delta")

		require.NoError(t, run(true, false))

		h1 := listingHashes(t, workdir, 1)
		h2 := listingHashes(t, workdir, 2)
		for _, name := range []string{"test_1.txt", "test_2.txt", "test_3.txt", "test_4.txt"} {
			assert.True(t, strings.HasPrefix(h1[name], "sha1:"), "path1 %s hash = %q", name, h1[name])
			assert.Len(t, strings.TrimPrefix(h1[name], "sha1:"), 40, "path1 %s sha1 length", name)
			assert.True(t, strings.HasPrefix(h2[name], "md5:"), "path2 %s hash = %q", name, h2[name])
			assert.Len(t, strings.TrimPrefix(h2[name], "md5:"), 32, "path2 %s md5 length", name)
		}

		// Subsequent unchanged run must not report false hash changes or safety abort.
		require.NoError(t, run(false, false))
	})

	t.Run("bidirectional edits and conflict renames", func(t *testing.T) {
		path1, path2, workdir, run := newSetup(t)
		writeFile(t, path1, "keep.txt", "unchanged")
		writeFile(t, path1, "edit1.txt", "v1")
		writeFile(t, path1, "edit2.txt", "v1")
		writeFile(t, path1, "conflict.txt", "base")

		require.NoError(t, run(true, false))

		// Bidirectional single-sided edits.
		writeFile(t, path1, "edit1.txt", "v2-from-path1")
		writeFile(t, path2, "edit2.txt", "v2-from-path2")
		require.NoError(t, run(false, false))
		require.NoError(t, run(false, false))

		// Conflict on both sides triggers conflict renames.
		writeFile(t, path1, "conflict.txt", "conflict-path1")
		writeFile(t, path2, "conflict.txt", "conflict-path2")
		require.NoError(t, run(false, false))

		h1 := listingHashes(t, workdir, 1)
		h2 := listingHashes(t, workdir, 2)
		for _, name := range []string{"keep.txt", "edit1.txt", "edit2.txt", "conflict.txt.conflict1", "conflict.txt.conflict2"} {
			assert.True(t, strings.HasPrefix(h1[name], "sha1:"), "path1 %s hash = %q", name, h1[name])
			assert.Len(t, strings.TrimPrefix(h1[name], "sha1:"), 40, "path1 %s sha1 length", name)
			assert.True(t, strings.HasPrefix(h2[name], "md5:"), "path2 %s hash = %q", name, h2[name])
			assert.Len(t, strings.TrimPrefix(h2[name], "md5:"), 32, "path2 %s md5 length", name)
		}

		// Unchanged run after conflict resolution must succeed cleanly.
		require.NoError(t, run(false, false))
	})

	t.Run("dry run", func(t *testing.T) {
		path1, path2, _, run := newSetup(t)
		writeFile(t, path1, "base.txt", "base")
		require.NoError(t, run(true, false))

		writeFile(t, path1, "new.txt", "new-file")
		require.NoError(t, run(false, true))
		_, err := os.Stat(filepath.Join(path2, "new.txt"))
		assert.True(t, os.IsNotExist(err), "dry run must not copy new.txt to path2")
	})

	t.Run("download hash fallback", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "bisync-dlhash")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		path1, path2 := filepath.Join(dir, "path1"), filepath.Join(dir, "path2")
		workdir := filepath.Join(dir, "workdir")
		require.NoError(t, os.Mkdir(path1, 0o755))
		require.NoError(t, os.Mkdir(path2, 0o755))
		writeFile(t, path1, "a.txt", "hello")

		run := func(resync bool) error {
			raw1, err := fs.NewFs(ctx, path1)
			require.NoError(t, err)
			raw2, err := fs.NewFs(ctx, path2)
			require.NoError(t, err)
			f1 := &hashRestrictedFs{Fs: raw1, name: "path1_sha1", hashes: hash.NewHashSet(hash.SHA1)}
			f2 := &hashRestrictedFs{Fs: raw2, name: "path2_none", hashes: hash.NewHashSet()}
			return Bisync(ctx, f1, f2, &Options{
				Workdir:     workdir,
				CompareFlag: "size,checksum",
				Compare:     CompareOpt{DownloadHash: true},
				Resync:      resync,
				CheckSync:   CheckSyncTrue,
				MaxDelete:   DefaultMaxDelete,
			})
		}

		require.NoError(t, run(true))
		h1 := listingHashes(t, workdir, 1)
		h2 := listingHashes(t, workdir, 2)
		assert.True(t, strings.HasPrefix(h1["a.txt"], "sha1:"), "path1 hash = %q", h1["a.txt"])
		assert.True(t, strings.HasPrefix(h2["a.txt"], "md5:"), "path2 hash = %q", h2["a.txt"])
		assert.Len(t, strings.TrimPrefix(h2["a.txt"], "md5:"), 32)
		require.NoError(t, run(false))
	})
}
