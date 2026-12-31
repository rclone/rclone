package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	fssync "github.com/rclone/rclone/fs/sync"
	"github.com/rclone/rclone/fs/walk"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/file"
	"github.com/rclone/rclone/lib/readers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

// Test copy with source file that's updating
func TestUpdatingCheck(t *testing.T) {
	r := fstest.NewRun(t)
	filePath := "sub dir/local test"
	r.WriteFile(filePath, "content", time.Now())

	fd, err := file.Open(path.Join(r.LocalName, filePath))
	if err != nil {
		t.Fatalf("failed opening file %q: %v", filePath, err)
	}
	defer func() {
		require.NoError(t, fd.Close())
	}()

	fi, err := fd.Stat()
	require.NoError(t, err)
	o := &Object{size: fi.Size(), modTime: fi.ModTime(), fs: &Fs{}}
	wrappedFd := readers.NewLimitedReadCloser(fd, -1)
	hash, err := hash.NewMultiHasherTypes(hash.Supported())
	require.NoError(t, err)
	in := localOpenFile{
		o:    o,
		in:   wrappedFd,
		hash: hash,
		fd:   fd,
	}

	buf := make([]byte, 1)
	_, err = in.Read(buf)
	require.NoError(t, err)

	r.WriteFile(filePath, "content updated", time.Now())
	_, err = in.Read(buf)
	require.Errorf(t, err, "can't copy - source file is being updated")

	// turn the checking off and try again
	in.o.fs.opt.NoCheckUpdated = true

	r.WriteFile(filePath, "content updated", time.Now())
	_, err = in.Read(buf)
	require.NoError(t, err)
}

// Test corrupted on transfer
// should error due to size/hash mismatch
func TestVerifyCopy(t *testing.T) {
	t.Skip("FIXME this test is unreliable")
	r := fstest.NewRun(t)
	filePath := "sub dir/local test"
	r.WriteFile(filePath, "some content", time.Now())
	src, err := r.Flocal.NewObject(context.Background(), filePath)
	require.NoError(t, err)
	src.(*Object).fs.opt.NoCheckUpdated = true

	for i := range 100 {
		go r.WriteFile(src.Remote(), fmt.Sprintf("some new content %d", i), src.ModTime(context.Background()))
	}
	_, err = operations.Copy(context.Background(), r.Fremote, nil, filePath+"2", src)
	assert.Error(t, err)
}

// Test server-side copy over an existing file
func TestCopyOverExisting(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	doCopy := r.Flocal.Features().Copy
	if doCopy == nil {
		t.Skip("local backend has no server-side copy on this platform")
	}
	t1 := fstest.Time("2001-02-03T04:05:06.499999999Z")
	t2 := fstest.Time("2002-02-03T04:05:06.499999999Z")
	file1 := r.WriteFile("a.txt", "hello1", t1)
	file2 := r.WriteFile("b.txt", "HELLO2 longer", t2)

	src, err := r.Flocal.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	dst, err := doCopy(ctx, src, file2.Path)
	require.NoError(t, err)
	assert.Equal(t, file2.Path, dst.Remote())

	file2.Size = file1.Size
	file2.Hashes = file1.Hashes
	file2.ModTime = file1.ModTime
	r.CheckLocalItems(t, file1, file2)
}

// skipIfNoSymlinks skips the test if this process can't create symlinks.
//
// Windows grants the privilege only to an elevated process or one running with
// Developer Mode enabled, so an ordinary user gets ERROR_PRIVILEGE_NOT_HELD.
func skipIfNoSymlinks(t *testing.T) {
	t.Helper()
	if err := os.Symlink("target", filepath.Join(t.TempDir(), "link")); err != nil {
		t.Skipf("Skipping as symlinks are unavailable: %v", err)
	}
}

func TestSymlink(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	dir := f.root

	// Write a file
	modTime1 := fstest.Time("2001-02-03T04:05:10.123123123Z")
	file1 := r.WriteFile("file.txt", "hello", modTime1)

	// Write a symlink
	modTime2 := fstest.Time("2002-02-03T04:05:10.123123123Z")
	symlinkPath := filepath.Join(dir, "symlink.txt")
	require.NoError(t, os.Symlink("file.txt", symlinkPath))
	require.NoError(t, lChtimes(symlinkPath, modTime2, modTime2))

	// Object viewed as symlink
	file2 := fstest.NewItem("symlink.txt"+fs.LinkSuffix, "file.txt", modTime2)

	// Object viewed as destination
	file2d := fstest.NewItem("symlink.txt", "hello", modTime1)

	// Check with no symlink flags
	r.CheckLocalItems(t, file1)
	r.CheckRemoteItems(t)

	// Set fs into "-L" mode
	f.opt.FollowSymlinks = true
	f.opt.TranslateSymlinks = false
	f.lstat = os.Stat

	r.CheckLocalItems(t, file1, file2d)
	r.CheckRemoteItems(t)

	// Set fs into "-l" mode
	f.opt.FollowSymlinks = false
	f.opt.TranslateSymlinks = true
	f.lstat = os.Lstat

	fstest.CheckListingWithPrecision(t, r.Flocal, []fstest.Item{file1, file2}, nil, fs.ModTimeNotSupported)
	if haveLChtimes {
		r.CheckLocalItems(t, file1, file2)
	}

	// Create a symlink
	modTime3 := fstest.Time("2002-03-03T04:05:10.123123123Z")
	file3 := r.WriteObjectTo(ctx, r.Flocal, "symlink2.txt"+fs.LinkSuffix, "file.txt", modTime3, false)
	fstest.CheckListingWithPrecision(t, r.Flocal, []fstest.Item{file1, file2, file3}, nil, fs.ModTimeNotSupported)
	if haveLChtimes {
		r.CheckLocalItems(t, file1, file2, file3)
	}

	// Check it got the correct contents
	symlinkPath = filepath.Join(dir, "symlink2.txt")
	fi, err := os.Lstat(symlinkPath)
	require.NoError(t, err)
	assert.False(t, fi.Mode().IsRegular())
	linkText, err := os.Readlink(symlinkPath)
	require.NoError(t, err)
	assert.Equal(t, "file.txt", linkText)

	// Check that NewObject gets the correct object
	o, err := r.Flocal.NewObject(ctx, "symlink2.txt"+fs.LinkSuffix)
	require.NoError(t, err)
	assert.Equal(t, "symlink2.txt"+fs.LinkSuffix, o.Remote())
	assert.Equal(t, int64(8), o.Size())

	// Check that NewObject doesn't see the non suffixed version
	_, err = r.Flocal.NewObject(ctx, "symlink2.txt")
	require.Equal(t, fs.ErrorObjectNotFound, err)

	// Check that NewFs works with the suffixed version and --links
	f2, err := NewFs(ctx, "local", filepath.Join(dir, "symlink2.txt"+fs.LinkSuffix), configmap.Simple{
		"links": "true",
	})
	require.Equal(t, fs.ErrorIsFile, err)
	require.Equal(t, dir, f2.(*Fs).root)

	// Check that NewFs doesn't see the non suffixed version with --links
	f2, err = NewFs(ctx, "local", filepath.Join(dir, "symlink2.txt"), configmap.Simple{
		"links": "true",
	})
	require.Equal(t, errLinksNeedsSuffix, err)
	require.Nil(t, f2)

	// Check reading the object
	in, err := o.Open(ctx)
	require.NoError(t, err)
	contents, err := io.ReadAll(in)
	require.NoError(t, err)
	require.Equal(t, "file.txt", string(contents))
	require.NoError(t, in.Close())

	// Check reading the object with range
	in, err = o.Open(ctx, &fs.RangeOption{Start: 2, End: 5})
	require.NoError(t, err)
	contents, err = io.ReadAll(in)
	require.NoError(t, err)
	require.Equal(t, "file.txt"[2:5+1], string(contents))
	require.NoError(t, in.Close())
}

// TestSymlinkRangeBeyondEnd checks range requests on a translated
// symlink's target string don't panic.
func TestSymlinkRangeBeyondEnd(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	const target = "file.txt"
	require.NoError(t, putLink(ctx, f, "symlink.txt", target))

	o, err := f.NewObject(ctx, "symlink.txt"+fs.LinkSuffix)
	require.NoError(t, err)

	// An offset just past the end and a wildly large offset must both read
	// empty rather than panicking.
	for _, start := range []int64{int64(len(target)), int64(len(target)) + 1, math.MaxInt64} {
		in, err := o.Open(ctx, &fs.RangeOption{Start: start, End: -1})
		require.NoError(t, err)
		contents, err := io.ReadAll(in)
		require.NoError(t, err)
		require.Empty(t, string(contents))
		require.NoError(t, in.Close())
	}
}

func TestSymlinkError(t *testing.T) {
	m := configmap.Simple{
		"links":      "true",
		"copy_links": "true",
	}
	_, err := NewFs(context.Background(), "local", "/", m)
	assert.Equal(t, errLinksAndCopyLinks, err)
}

// putLink writes target as a translated link object (name + ".rclonelink") on f.
func putLink(ctx context.Context, f fs.Fs, name, target string) error {
	in := bytes.NewBufferString(target)
	src := object.NewStaticObjectInfo(name+fs.LinkSuffix, fstest.Time("2001-02-03T04:05:10Z"), int64(len(target)), true, nil, nil)
	_, err := f.Put(ctx, in, src)
	return err
}

// putFile writes content as a regular object on f.
func putFile(ctx context.Context, f fs.Fs, remote, content string) error {
	in := bytes.NewBufferString(content)
	src := object.NewStaticObjectInfo(remote, fstest.Time("2001-02-03T04:05:10Z"), int64(len(content)), true, nil, nil)
	_, err := f.Put(ctx, in, src)
	return err
}

// linksMode puts f into "-l/--links" mode, as if --links or the backend
// links=true option were set.
func linksMode(f *Fs) {
	f.opt.FollowSymlinks = false
	f.opt.TranslateSymlinks = true
	f.lstat = os.Lstat
}

// TestSymlinkTargetTooLong checks that a .rclonelink object whose body is
// far bigger than any path is refused without being buffered in memory,
// and that nothing is created at the destination.
func TestSymlinkTargetTooLong(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// A source which never ends, so the read must be bounded
	src := object.NewStaticObjectInfo("big"+fs.LinkSuffix, fstest.Time("2001-02-03T04:05:10Z"), -1, true, nil, nil)
	in := readers.NewCountingReader(readers.NewPatternReader(1 << 40))
	_, err := f.Put(ctx, in, src)
	require.ErrorIs(t, err, errLinkTargetTooLong)
	assert.True(t, fserrors.IsNoRetryError(err))
	assert.LessOrEqual(t, in.BytesRead(), uint64(maxLinkTargetSize+1), "read more of the body than needed")

	_, err = os.Lstat(filepath.Join(f.root, "big"))
	assert.True(t, os.IsNotExist(err), "nothing should be created for a refused symlink")
}

// TestSymlinkEscapeWriteThroughBlocked mirrors the GHSA-cf44-9pgv-m4xc PoC: a
// malicious --links source serves "pwn.rclonelink" whose body is a path outside
// the destination, plus a sibling "pwn/authkeys" that sorts after it and would
// be written through the planted symlink. rclone reproduces the symlink (a
// faithful backup of the source) but must refuse to write through it, so
// nothing lands outside the destination (CWE-59).
func TestSymlinkEscapeWriteThroughBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	// A directory outside the destination the attacker wants to write into
	evil := t.TempDir()
	evilFile := filepath.Join(evil, "authkeys")

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// The symlink is reproduced faithfully, pointing outside the destination.
	require.NoError(t, putLink(ctx, f, "pwn", evil))
	link := filepath.Join(f.root, "pwn")
	fi, err := os.Lstat(link)
	require.NoError(t, err)
	require.True(t, fi.Mode()&os.ModeSymlink != 0, "symlink should be reproduced faithfully")
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, evil, target)

	// But writing the sibling object through it must be refused.
	err = putFile(ctx, f, "pwn/authkeys", "PWNED")
	require.Error(t, err, "writing through a planted symlink should be refused")

	// Nothing escaped the destination.
	_, err = os.Stat(evilFile)
	require.True(t, os.IsNotExist(err), "a file escaped the destination into %q", evilFile)
}

// TestSymlinkEscapeNestedBlocked covers the chained variant: an in-tree symlink
// "evil" -> "." (the destination root) is created, then "evil/pwn" -> outside
// is planted through it, then a write nested under that. Every component is
// re-validated against the root, so the write-through is refused and nothing
// escapes.
func TestSymlinkEscapeNestedBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()
	evilFile := filepath.Join(evil, "authkeys")

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	require.NoError(t, putLink(ctx, f, "evil", "."))
	require.NoError(t, putLink(ctx, f, "evil/pwn", evil))

	err := putFile(ctx, f, "evil/pwn/authkeys", "PWNED")
	require.Error(t, err, "writing through a nested planted symlink should be refused")

	_, err = os.Stat(evilFile)
	require.True(t, os.IsNotExist(err), "a file escaped the destination into %q", evilFile)
}

// TestSymlinkEscapeConcurrent races symlink creation against the sibling write
// for many pairs at once, exercising the time-of-check/time-of-use window.
// os.Root resolves relative to a directory file descriptor, so whatever the
// interleaving nothing may escape the destination.
func TestSymlinkEscapeConcurrent(t *testing.T) {
	ctx := context.Background()

	evil := t.TempDir()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	const pairs = 50
	var wg sync.WaitGroup
	for i := range pairs {
		name := fmt.Sprintf("pwn%d", i)
		wg.Add(2)
		go func() { defer wg.Done(); _ = putLink(ctx, f, name, evil) }()
		go func() { defer wg.Done(); _ = putFile(ctx, f, name+"/authkeys", "PWNED") }()
	}
	wg.Wait()

	entries, err := os.ReadDir(evil)
	require.NoError(t, err)
	require.Empty(t, entries, "files escaped the destination into %q", evil)
}

// TestSymlinkInTreeWriteThroughWorks checks the fix doesn't break legitimate
// use: an in-tree symlink to a sibling directory can still be created and
// written through, since that write stays inside the destination.
func TestSymlinkInTreeWriteThroughWorks(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	require.NoError(t, putFile(ctx, f, "sub/keep.txt", "hello"))
	require.NoError(t, putLink(ctx, f, "link", "sub"))

	require.NoError(t, putFile(ctx, f, "link/file.txt", "world"))

	// The write landed in the real sibling directory, inside the destination.
	got, err := os.ReadFile(filepath.Join(f.root, "sub", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, "world", string(got))
}

// TestSymlinkSkippedWriteThroughBlocked checks that without -L or -l a
// symlink, which is skipped when listing and reading, isn't written
// through either, so a write to its name can't land outside the root.
func TestSymlinkSkippedWriteThroughBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("ORIGINAL"), 0666))
	created := filepath.Join(outside, "created.txt")

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	defer func() {
		f.opt.FollowSymlinks = false
		f.opt.TranslateSymlinks = false
		f.lstat = os.Lstat
	}()
	f.opt.FollowSymlinks = false
	f.opt.TranslateSymlinks = false
	f.lstat = os.Lstat

	require.NoError(t, os.MkdirAll(f.root, 0777))
	require.NoError(t, os.Symlink(secret, filepath.Join(f.root, "link.txt")))
	require.NoError(t, os.Symlink(created, filepath.Join(f.root, "dangling.txt")))

	err := putFile(ctx, f, "link.txt", "PWNED")
	require.ErrorIs(t, err, errWriteSymlink)
	_, err = f.OpenWriterAt(ctx, "link.txt", 5)
	require.ErrorIs(t, err, errWriteSymlink)
	got, err := os.ReadFile(secret)
	require.NoError(t, err)
	assert.Equal(t, "ORIGINAL", string(got))

	err = putFile(ctx, f, "dangling.txt", "CREATED")
	require.ErrorIs(t, err, errWriteSymlink)
	_, err = os.Lstat(created)
	assert.True(t, os.IsNotExist(err), "a file was created outside the root")

	// With -L the symlink is treated as the file it points to
	f.opt.FollowSymlinks = true
	f.lstat = os.Stat
	require.NoError(t, putFile(ctx, f, "link.txt", "UPDATED"))
	got, err = os.ReadFile(secret)
	require.NoError(t, err)
	assert.Equal(t, "UPDATED", string(got))
}

// TestSymlinkSkippedReadBlocked checks that without -L or -l a symlink,
// which is skipped when listing, can't be found by name or read through,
// so its target outside the root can't be read or have its metadata set.
func TestSymlinkSkippedReadBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("SECRET"), 0600))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	defer func() {
		f.opt.FollowSymlinks = false
		f.opt.TranslateSymlinks = false
		f.lstat = os.Lstat
	}()
	f.opt.FollowSymlinks = false
	f.opt.TranslateSymlinks = false
	f.lstat = os.Lstat

	require.NoError(t, os.MkdirAll(f.root, 0777))
	link := filepath.Join(f.root, "link.txt")
	require.NoError(t, os.Symlink(secret, link))

	_, err := f.NewObject(ctx, "link.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)

	// A file replaced with a symlink after it was found isn't read through
	require.NoError(t, putFile(ctx, f, "swap.txt", "SWAP"))
	o, err := f.NewObject(ctx, "swap.txt")
	require.NoError(t, err)
	swap := filepath.Join(f.root, "swap.txt")
	require.NoError(t, os.Remove(swap))
	require.NoError(t, os.Symlink(secret, swap))
	_, err = o.Open(ctx)
	assert.ErrorIs(t, err, errReadSymlink)
	_, err = o.Hash(ctx, hash.MD5)
	assert.ErrorIs(t, err, errReadSymlink)

	// With -L the symlink is treated as the file it points to
	f.opt.FollowSymlinks = true
	f.lstat = os.Stat
	o, err = f.NewObject(ctx, "link.txt")
	require.NoError(t, err)
	in, err := o.Open(ctx)
	require.NoError(t, err)
	got, err := io.ReadAll(in)
	require.NoError(t, in.Close())
	require.NoError(t, err)
	assert.Equal(t, "SECRET", string(got))
}

// TestDirMetadataThroughPlantedSymlinkBlocked checks metadata +
// symlinks can't write outside the root.
func TestDirMetadataThroughPlantedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and unix modes not applicable on Windows")
	}
	ctx := context.Background()

	// A directory outside the destination whose metadata the attacker targets.
	evil := t.TempDir()
	evilDir := filepath.Join(evil, "secret.d")
	require.NoError(t, os.Mkdir(evilDir, 0700))
	evilMtime := fstest.Time("2016-06-07T08:09:10Z")
	require.NoError(t, os.Chtimes(evilDir, evilMtime, evilMtime))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// The planted symlink dst/pwn -> outside, faithfully reproduced by --links.
	require.NoError(t, putLink(ctx, f, "pwn", evilDir))

	// The source now presents "pwn" as a directory with attacker-chosen mode
	// and mtime. Applying it must not reach through the planted symlink.
	metadata := fs.Metadata{
		"mode":  "0777",
		"mtime": "2001-02-03T04:05:06Z",
	}
	_, err := f.MkdirMetadata(ctx, "pwn", metadata)
	require.Error(t, err, "applying metadata through a planted symlink should be refused")

	// The outside directory's mode and mtime must be unchanged.
	fi, err := os.Stat(evilDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), fi.Mode().Perm(), "chmod escaped through planted symlink to %q", evilDir)
	require.True(t, fi.ModTime().Equal(evilMtime), "chtimes escaped through planted symlink to %q", evilDir)
}

// TestDirSetModTimeThroughPlantedSymlinkBlocked checks we can't
// chtimes outside the root with --links
func TestDirSetModTimeThroughPlantedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks not applicable on Windows")
	}
	ctx := context.Background()

	evil := t.TempDir()
	evilDir := filepath.Join(evil, "secret.d")
	require.NoError(t, os.Mkdir(evilDir, 0700))
	evilMtime := fstest.Time("2016-06-07T08:09:10Z")
	require.NoError(t, os.Chtimes(evilDir, evilMtime, evilMtime))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	require.NoError(t, putLink(ctx, f, "pwn", evilDir))

	err := f.DirSetModTime(ctx, "pwn", fstest.Time("2001-02-03T04:05:06Z"))
	require.Error(t, err, "setting dir modtime through a planted symlink should be refused")

	fi, err := os.Stat(evilDir)
	require.NoError(t, err)
	require.True(t, fi.ModTime().Equal(evilMtime), "chtimes escaped through planted symlink to %q", evilDir)
}

// TestDirMetadataInTreeWorks checks the root confinement doesn't
// break legitimate dir metadata.
func TestDirMetadataInTreeWorks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix modes not applicable on Windows")
	}
	ctx := context.Background()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	metadata := fs.Metadata{
		"mode":  "0705",
		"mtime": "2001-02-03T04:05:06Z",
	}
	_, err := f.MkdirMetadata(ctx, "sub", metadata)
	require.NoError(t, err)

	fi, err := os.Stat(filepath.Join(f.root, "sub"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0705), fi.Mode().Perm())
	require.True(t, fi.ModTime().Equal(fstest.Time("2001-02-03T04:05:06Z")))
}

// TestDirBTimeThroughPlantedSymlinkBlocked checks a btime write
// through a symlink can't escape the root.
func TestDirBTimeThroughPlantedSymlinkBlocked(t *testing.T) {
	if !haveSetBTime {
		t.Skip("birth time is not settable on this OS")
	}
	ctx := context.Background()

	evil := t.TempDir()
	evilDir := filepath.Join(evil, "secret.d")
	require.NoError(t, os.Mkdir(evilDir, 0700))

	// Read the outside dir's btime through a local Fs rooted at evil.
	evilFsRaw, err := NewFs(ctx, "local", evil, configmap.Simple{})
	require.NoError(t, err)
	evilFs := evilFsRaw.(*Fs)
	readBTime := func() string {
		o, err := evilFs.newObject("secret.d")
		require.NoError(t, err)
		require.NoError(t, o.lstat())
		m, err := o.Metadata(ctx)
		require.NoError(t, err)
		return m["btime"]
	}
	before := readBTime()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)
	require.NoError(t, putLink(ctx, f, "pwn", evilDir))

	_, _ = f.MkdirMetadata(ctx, "pwn", fs.Metadata{"btime": "2001-02-03T04:05:06Z"})

	require.Equal(t, before, readBTime(), "btime escaped through planted symlink to %q", evilDir)
}

// TestMkdirMetadataThroughPlantedSymlinkBlocked checks MkdirMetadata can't
// be fooled into treating a directory outside the root, reached through a
// planted symlink, as the directory to apply metadata to.
func TestMkdirMetadataThroughPlantedSymlinkBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()
	evilDir := filepath.Join(evil, "secret.d")
	require.NoError(t, os.Mkdir(evilDir, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(evilDir, "sub"), 0700))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// Control: an existing in-tree directory is found as normal.
	require.NoError(t, f.Mkdir(ctx, "sub"))
	_, err := f.MkdirMetadata(ctx, "sub", nil)
	require.NoError(t, err)

	// The planted symlink dst/pwn -> outside, faithfully reproduced by --links.
	require.NoError(t, putLink(ctx, f, "pwn", evilDir))

	// "pwn/sub" exists outside the root but must not be found through the
	// planted symlink, and must not be created there either.
	_, err = f.MkdirMetadata(ctx, "pwn/sub", nil)
	require.Error(t, err, "finding a directory through a planted symlink should be refused")
	_, err = f.MkdirMetadata(ctx, "pwn/new", nil)
	require.Error(t, err, "making a directory through a planted symlink should be refused")
	_, err = os.Lstat(filepath.Join(evilDir, "new"))
	require.True(t, os.IsNotExist(err), "a directory escaped the destination into %q", evilDir)
}

// TestRemoveThroughPlantedSymlinkBlocked checks Remove and Rmdir can't
// delete anything outside the root through a planted symlink.
func TestRemoveThroughPlantedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		// os.Root.Symlink makes a file symlink to a directory outside
		// the root, which Windows can't traverse, so the planted link
		// can't reach the outside files.
		t.Skip("planted directory symlinks can't be traversed on Windows")
	}
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()
	evilFile := filepath.Join(evil, "secret.txt")
	require.NoError(t, os.WriteFile(evilFile, []byte("keep me"), 0600))
	evilDir := filepath.Join(evil, "secret.d")
	require.NoError(t, os.Mkdir(evilDir, 0700))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// Control: in-tree removals work as normal.
	require.NoError(t, putFile(ctx, f, "file.txt", "data"))
	o, err := f.NewObject(ctx, "file.txt")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
	require.NoError(t, f.Mkdir(ctx, "dir"))
	require.NoError(t, f.Rmdir(ctx, "dir"))

	// The planted symlink dst/pwn -> outside, faithfully reproduced by --links.
	require.NoError(t, putLink(ctx, f, "pwn", evil))

	// Removing the outside file and directory named through the planted
	// symlink must be refused. The outside file can't be found, so make
	// its object directly to check Remove too.
	_, err = f.NewObject(ctx, "pwn/secret.txt")
	require.Error(t, err, "finding a file through a planted symlink should be refused")
	o, err = f.newObject("pwn/secret.txt")
	require.NoError(t, err)
	err = o.Remove(ctx)
	require.Error(t, err, "removing through a planted symlink should be refused")
	_, err = os.Lstat(evilFile)
	require.NoError(t, err, "a file was removed outside the destination at %q", evilFile)

	err = f.Rmdir(ctx, "pwn/secret.d")
	require.Error(t, err, "removing a directory through a planted symlink should be refused")
	_, err = os.Lstat(evilDir)
	require.NoError(t, err, "a directory was removed outside the destination at %q", evilDir)
}

// TestReadThroughPlantedSymlinkBlocked checks files and directories outside
// the root can't be found, listed or read through a planted symlink.
func TestReadThroughPlantedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("planted directory symlinks can't be traversed on Windows")
	}
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(evil, "file"), []byte("SECRET"), 0600))
	require.NoError(t, os.Symlink("SECRET", filepath.Join(evil, "link")))
	require.NoError(t, os.Mkdir(filepath.Join(evil, "sub"), 0700))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)
	require.NoError(t, putFile(ctx, f, "dir/file", "data"))
	require.NoError(t, putLink(ctx, f, "dir/link", "file"))
	o, err := f.NewObject(ctx, "dir/file")
	require.NoError(t, err)

	// Control: a symlink which stays inside the root is followed.
	require.NoError(t, putLink(ctx, f, "inside", "dir"))
	_, err = f.NewObject(ctx, "inside/file")
	require.NoError(t, err)
	entries, err := f.List(ctx, "inside")
	require.NoError(t, err)
	require.Len(t, entries, 2)

	require.NoError(t, putLink(ctx, f, "pwn", evil))
	for _, remote := range []string{"pwn/file", "pwn/link.rclonelink"} {
		_, err = f.NewObject(ctx, remote)
		require.Error(t, err, remote)
	}
	for _, dir := range []string{"pwn", "pwn/sub"} {
		_, err = f.List(ctx, dir)
		require.ErrorIs(t, err, fs.ErrorDirNotFound, dir)
	}

	// An object found before its directory became a symlink can't be read.
	require.NoError(t, os.Rename(filepath.Join(f.root, "dir"), filepath.Join(f.root, "old")))
	require.NoError(t, putLink(ctx, f, "dir", evil))
	_, err = o.Open(ctx)
	require.Error(t, err)
	_, err = f.openRead(filepath.Join(f.root, "dir", "file"))
	require.Error(t, err)
	_, err = f.readlink(filepath.Join(f.root, "dir", "link"))
	require.Error(t, err)
}

// TestMoveFromPlantedSymlinkBlocked checks Move and DirMove can't take a
// file or directory from outside the root when the directory of the source
// has become a symlink since it was found.
func TestMoveFromPlantedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("planted directory symlinks can't be traversed on Windows")
	}
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()
	evilFile := filepath.Join(evil, "file")
	evilDir := filepath.Join(evil, "sub")
	require.NoError(t, os.WriteFile(evilFile, []byte("SECRET"), 0600))
	require.NoError(t, os.Mkdir(evilDir, 0700))

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// Control: in-tree moves work as normal.
	require.NoError(t, putFile(ctx, f, "dir/a", "data"))
	a, err := f.NewObject(ctx, "dir/a")
	require.NoError(t, err)
	_, err = f.Move(ctx, a, "dir/file")
	require.NoError(t, err)
	o, err := f.NewObject(ctx, "dir/file")
	require.NoError(t, err)

	require.NoError(t, os.Rename(filepath.Join(f.root, "dir"), filepath.Join(f.root, "old")))
	require.NoError(t, putLink(ctx, f, "dir", evil))

	_, err = f.Move(ctx, o, "stolen")
	require.Error(t, err)
	require.FileExists(t, evilFile)
	require.NoFileExists(t, filepath.Join(f.root, "stolen"))

	require.Error(t, f.DirMove(ctx, f, "dir/sub", "stolendir"))
	require.DirExists(t, evilDir)
	require.NoDirExists(t, filepath.Join(f.root, "stolendir"))
}

func TestRemoveAfterTypeChange(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	require.NoError(t, putFile(ctx, f, "wasfile", "data"))
	fileObj, err := f.NewObject(ctx, "wasfile")
	require.NoError(t, err)
	require.NoError(t, putLink(ctx, f, "wasfile", "target"))
	require.NoError(t, fileObj.Remove(ctx))
	target, err := os.Readlink(filepath.Join(f.root, "wasfile"))
	require.NoError(t, err)
	assert.Equal(t, "target", target)

	require.NoError(t, putLink(ctx, f, "waslink", "target"))
	linkObj, err := f.NewObject(ctx, "waslink"+fs.LinkSuffix)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(f.root, "waslink")))
	require.NoError(t, putFile(ctx, f, "waslink", "data"))
	require.NoError(t, linkObj.Remove(ctx))
	data, err := os.ReadFile(filepath.Join(f.root, "waslink"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(data))

	linkObj, err = f.NewObject(ctx, "wasfile"+fs.LinkSuffix)
	require.NoError(t, err)
	require.NoError(t, linkObj.Remove(ctx))
	fileObj, err = f.NewObject(ctx, "waslink")
	require.NoError(t, err)
	require.NoError(t, fileObj.Remove(ctx))
	require.NoFileExists(t, filepath.Join(f.root, "wasfile"))
	require.NoFileExists(t, filepath.Join(f.root, "waslink"))
}

func TestMoveAfterTypeChange(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	require.NoError(t, putFile(ctx, f, "wasfile", "data"))
	fileObj, err := f.NewObject(ctx, "wasfile")
	require.NoError(t, err)
	require.NoError(t, putLink(ctx, f, "wasfile", "target"))
	_, err = f.Move(ctx, fileObj, "moved")
	require.Error(t, err)
	target, err := os.Readlink(filepath.Join(f.root, "wasfile"))
	require.NoError(t, err)
	assert.Equal(t, "target", target)
	_, err = os.Lstat(filepath.Join(f.root, "moved"))
	require.True(t, os.IsNotExist(err))

	linkObj, err := f.NewObject(ctx, "wasfile"+fs.LinkSuffix)
	require.NoError(t, err)
	_, err = f.Move(ctx, linkObj, "moved"+fs.LinkSuffix)
	require.NoError(t, err)
	target, err = os.Readlink(filepath.Join(f.root, "moved"))
	require.NoError(t, err)
	assert.Equal(t, "target", target)
}

func TestSyncLinksTypeChange(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	fsrc, fdst := r.Flocal.(*Fs), r.Fremote.(*Fs)
	linksMode(fsrc)
	linksMode(fdst)
	accounting.Stats(ctx).ResetErrors()

	require.NoError(t, putFile(ctx, fsrc, "tolink", "data"))
	require.NoError(t, putLink(ctx, fsrc, "tofile", "target"))
	require.NoError(t, fssync.Sync(ctx, fdst, fsrc, false))

	require.NoError(t, putLink(ctx, fsrc, "tolink", "target"))
	require.NoError(t, os.Remove(filepath.Join(fsrc.root, "tofile")))
	require.NoError(t, putFile(ctx, fsrc, "tofile", "data"))
	require.NoError(t, fssync.Sync(ctx, fdst, fsrc, false))

	target, err := os.Readlink(filepath.Join(fdst.root, "tolink"))
	require.NoError(t, err)
	assert.Equal(t, "target", target)
	fi, err := os.Lstat(filepath.Join(fdst.root, "tofile"))
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
}

// TestDirMoveThroughPlantedSymlinkBlocked checks DirMove can't move a
// directory out of the root through a planted symlink.
func TestDirMoveThroughPlantedSymlinkBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()

	evil := t.TempDir()

	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	// Control: an in-tree directory move works as normal.
	require.NoError(t, f.Mkdir(ctx, "dir"))
	require.NoError(t, f.DirMove(ctx, f, "dir", "sub/moved"))

	// The planted symlink dst/pwn -> outside, faithfully reproduced by --links.
	require.NoError(t, putLink(ctx, f, "pwn", evil))

	err := f.DirMove(ctx, f, "sub/moved", "pwn/moved")
	require.Error(t, err, "moving a directory through a planted symlink should be refused")
	_, err = os.Lstat(filepath.Join(evil, "moved"))
	require.True(t, os.IsNotExist(err), "a directory escaped the destination into %q", evil)
	_, err = os.Lstat(filepath.Join(f.root, "sub", "moved"))
	require.NoError(t, err, "the directory should still be in the destination")
}

// symlinkDir makes link point to the directory target. On Windows it makes
// a junction as, unlike a symlink, that needs no privileges.
func symlinkDir(t *testing.T, target, link string) {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		require.NoError(t, err, "mklink failed: %s", out)
		return
	}
	require.NoError(t, os.Symlink(target, link))
}

// TestDirMoveThroughSwappedSymlinkBlocked checks the rename DirMove does
// can't place a directory outside the root when a destination directory has
// been swapped for a symlink after it was checked.
func TestDirMoveThroughSwappedSymlinkBlocked(t *testing.T) {
	for _, test := range []struct {
		name      string
		srcInRoot bool
	}{
		{"SourceInRoot", true},
		{"SourceOutsideRoot", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()

			evil := t.TempDir()

			fRaw, err := NewFs(ctx, "local", t.TempDir(), configmap.Simple{"links": "true"})
			require.NoError(t, err)
			f := fRaw.(*Fs)
			srcRoot := f.root
			if !test.srcInRoot {
				srcRoot = t.TempDir()
			}
			mkSrc := func(name string) string {
				dir := filepath.Join(srcRoot, name)
				require.NoError(t, os.Mkdir(dir, 0777))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("PAYLOAD"), 0600))
				return dir
			}

			// Control: a directory moves into a destination directory as normal.
			gate := filepath.Join(f.root, "gate")
			require.NoError(t, os.Mkdir(gate, 0777))
			require.NoError(t, f.rename(mkSrc("control"), filepath.Join(gate, "control")))
			got, err := os.ReadFile(filepath.Join(gate, "control", "file.txt"))
			require.NoError(t, err)
			require.Equal(t, "PAYLOAD", string(got))

			// The state left by swapping gate for a symlink after it was checked.
			require.NoError(t, os.Rename(gate, filepath.Join(f.root, "aside")))
			symlinkDir(t, evil, gate)

			src := mkSrc("source")
			err = f.rename(src, filepath.Join(gate, "escaped"))
			require.Error(t, err, "moving through a swapped symlink should be refused")
			entries, err := os.ReadDir(evil)
			require.NoError(t, err)
			require.Empty(t, entries, "a directory escaped the destination into %q", evil)
			_, err = os.Stat(filepath.Join(src, "file.txt"))
			require.NoError(t, err, "the source should be left in place")
		})
	}
}

// TestMoveThroughSwappedSymlinkBlocked checks Move can't overwrite a file
// outside the root when the destination directory is swapped for a symlink
// after it has been checked. The metadata mapper, which Move runs between
// creating the destination directory and renaming the file, does the swap.
func TestMoveThroughSwappedSymlinkBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell and directory symlinks")
	}
	for _, test := range []struct {
		name      string
		srcInRoot bool
	}{
		{"SourceInRoot", true},
		{"SourceOutsideRoot", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()

			evil := t.TempDir()
			evilFile := filepath.Join(evil, "victim.txt")
			require.NoError(t, os.WriteFile(evilFile, []byte("ORIGINAL"), 0600))

			fRaw, err := NewFs(ctx, "local", t.TempDir(), configmap.Simple{"links": "true"})
			require.NoError(t, err)
			f := fRaw.(*Fs)
			srcFs := f
			if !test.srcInRoot {
				srcFsRaw, err := NewFs(ctx, "local", t.TempDir(), configmap.Simple{"links": "true"})
				require.NoError(t, err)
				srcFs = srcFsRaw.(*Fs)
			}

			// Control: a move into a destination directory works as normal.
			require.NoError(t, putFile(ctx, srcFs, "control.txt", "CONTROL"))
			src, err := srcFs.NewObject(ctx, "control.txt")
			require.NoError(t, err)
			_, err = f.Move(ctx, src, "gate/control.txt")
			require.NoError(t, err)
			got, err := os.ReadFile(filepath.Join(f.root, "gate", "control.txt"))
			require.NoError(t, err)
			require.Equal(t, "CONTROL", string(got))
			require.NoError(t, os.Remove(filepath.Join(f.root, "gate", "control.txt")))

			require.NoError(t, putFile(ctx, srcFs, "source.txt", "PAYLOAD"))
			src, err = srcFs.NewObject(ctx, "source.txt")
			require.NoError(t, err)

			gate := filepath.Join(f.root, "gate")
			ctx, ci := fs.AddConfig(ctx)
			ci.Metadata = true
			ci.MetadataMapper = fs.SpaceSepList{"sh", "-c", `rmdir "$0" && ln -s "$1" "$0" && cat`, gate, evil}
			_, err = f.Move(ctx, src, "gate/victim.txt")
			require.Error(t, err, "moving through a swapped symlink should be refused")

			fi, err := os.Lstat(gate)
			require.NoError(t, err)
			require.True(t, fi.Mode()&os.ModeSymlink != 0, "the mapper should have swapped the directory for a symlink")
			got, err = os.ReadFile(evilFile)
			require.NoError(t, err)
			require.Equal(t, "ORIGINAL", string(got), "a file outside the destination was overwritten")
			got, err = os.ReadFile(filepath.Join(srcFs.root, "source.txt"))
			require.NoError(t, err)
			require.Equal(t, "PAYLOAD", string(got), "the source should be left in place")
			entries, err := os.ReadDir(f.root)
			require.NoError(t, err)
			for _, entry := range entries {
				require.Contains(t, []string{"gate", "source.txt"}, entry.Name(), "unexpected file left in the destination")
			}
		})
	}
}

// TestEncodingEscapeBlocked checks that a name from a malicious source can't
// be decoded into path syntax which writes outside the destination.
func TestEncodingEscapeBlocked(t *testing.T) {
	ctx := context.Background()
	outer := t.TempDir()

	// What a source backend which encodes Dot returns from Remote() for an
	// object called "../marker.txt" - e.g. s3 listing the key
	// "tenant/../marker.txt" with the remote rooted at "tenant".
	remote := encoder.OS.ToStandardPath("../marker.txt")
	require.Equal(t, "．．/marker.txt", remote)

	// A file outside the destination the attacker wants to overwrite.
	marker := filepath.Join(outer, "marker.txt")
	require.NoError(t, os.WriteFile(marker, []byte("original"), 0600))

	// An encoding without Dot decodes the name back into "..".
	fRaw, err := NewFs(ctx, "local", filepath.Join(outer, "dst"), configmap.Simple{"encoding": "Slash"})
	require.NoError(t, err)
	f := fRaw.(*Fs)

	require.ErrorIs(t, putFile(ctx, f, remote, "PWNED"), errPathEscapes)
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "original", string(got), "a file outside the destination was overwritten")

	// The other entry points which resolve a name are refused too.
	require.ErrorIs(t, f.Mkdir(ctx, remote), errPathEscapes)
	require.ErrorIs(t, f.Rmdir(ctx, remote), errPathEscapes)
	_, err = f.NewObject(ctx, remote)
	require.ErrorIs(t, err, errPathEscapes)

	// Ordinary names in the same configuration still work.
	require.NoError(t, putFile(ctx, f, "sub/file.txt", "hello"))
	got, err = os.ReadFile(filepath.Join(f.root, "sub", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))

	// The entry points which take a name as a destination refuse it too.
	src, err := f.NewObject(ctx, "sub/file.txt")
	require.NoError(t, err)
	_, err = f.Move(ctx, src, remote)
	require.ErrorIs(t, err, errPathEscapes)
	require.ErrorIs(t, f.DirMove(ctx, f, "sub", remote), errPathEscapes)
	_, err = f.OpenWriterAt(ctx, remote, 5)
	require.ErrorIs(t, err, errPathEscapes)
	_, err = f.List(ctx, remote)
	require.ErrorIs(t, err, errPathEscapes)

	// With the default encoding the name is stored literally as fullwidth
	// dots, inside the destination.
	dRaw, err := NewFs(ctx, "local", filepath.Join(outer, "default"), configmap.Simple{"encoding": encoder.OS.String()})
	require.NoError(t, err)
	d := dRaw.(*Fs)
	require.NoError(t, putFile(ctx, d, remote, "safe"))
	got, err = os.ReadFile(filepath.Join(d.root, "．．", "marker.txt"))
	require.NoError(t, err)
	require.Equal(t, "safe", string(got))

	if runtime.GOOS == "windows" {
		// A backslash is a path separator on Windows, so an encoding
		// without BackSlash escapes the root even though it has Dot.
		wRaw, err := NewFs(ctx, "local", filepath.Join(outer, "win"), configmap.Simple{"encoding": "Slash,Dot"})
		require.NoError(t, err)
		require.ErrorIs(t, putFile(ctx, wRaw, `..\marker.txt`, "PWNED"), errPathEscapes)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		require.Equal(t, "original", string(got), "a file outside the destination was overwritten")
	}
}

// TestLocalPath checks which names localPath refuses. It must refuse
// exactly those which resolve outside the root - names which are merely
// unusual on the host platform are the OS's business, not ours.
func TestLocalPath(t *testing.T) {
	ctx := context.Background()
	fRaw, err := NewFs(ctx, "local", t.TempDir(), configmap.Simple{"encoding": "Raw"})
	require.NoError(t, err)
	f := fRaw.(*Fs)

	const refused = "!"
	for _, test := range []struct {
		name string
		want string // slash separated path relative to the root, or refused
	}{
		{name: "", want: "."},
		{name: "file.txt", want: "file.txt"},
		{name: "sub/file.txt", want: "sub/file.txt"},
		{name: "sub/../file.txt", want: "file.txt"},
		{name: "..", want: refused},
		{name: "../marker.txt", want: refused},
		{name: "sub/../../marker.txt", want: refused},
		// Windows reserved device names are ordinary file names to
		// rclone, which addresses the destination with \\?\ paths.
		{name: "NUL", want: "NUL"},
		{name: "sub/aux.c", want: "sub/aux.c"},
		// An absolute name resolves relative to the root, as it always has.
		{name: "/etc/passwd", want: "etc/passwd"},
	} {
		got, err := f.localPath(test.name)
		if test.want == refused {
			assert.ErrorIs(t, err, errPathEscapes, test.name)
			assert.True(t, fserrors.IsNoRetryError(err), test.name)
			continue
		}
		if assert.NoError(t, err, test.name) {
			assert.Equal(t, filepath.Join(f.root, filepath.FromSlash(test.want)), got, test.name)
		}
	}
}

// TestLinkSuffixEscapeBlocked checks that in --links mode a name which
// passes the root check with its ".rclonelink" suffix can't escape the
// destination once the suffix is removed: "...rclonelink" must not
// become "..", the parent of the root.
func TestLinkSuffixEscapeBlocked(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	outer := t.TempDir()
	newLinksFs := func(dir, encoding string) *Fs {
		fRaw, err := NewFs(ctx, "local", filepath.Join(outer, dir), configmap.Simple{"encoding": encoding})
		require.NoError(t, err)
		f := fRaw.(*Fs)
		linksMode(f)
		require.NoError(t, f.Mkdir(ctx, ""))
		return f
	}
	f := newLinksFs("dst", encoder.OS.String())
	s := newLinksFs("slash", "Slash")

	// Stamp the parent of the destinations so a write to it shows up.
	before := fstest.Time("2011-12-25T12:59:59Z")
	require.NoError(t, os.Chtimes(outer, before, before))
	parentUnchanged := func() {
		t.Helper()
		fi, err := os.Lstat(outer)
		require.NoError(t, err)
		assert.True(t, fi.ModTime().Equal(before), "the parent of the destination was modified")
	}

	// A directory called "...rclonelink" is created under its own name
	// and its metadata goes there, not to the parent of the root which
	// trimming the suffix off its path would address.
	remote := ".." + fs.LinkSuffix
	metadata := fs.Metadata{"mtime": "2001-02-03T04:05:06Z"}
	_, err := f.MkdirMetadata(ctx, remote, metadata)
	require.NoError(t, err)
	parentUnchanged()

	// A file called "...rclonelink" is a link called "..", which the
	// default encoding stores as fullwidth dots like any other name.
	require.NoError(t, putFile(ctx, f, remote, "target"))
	fi, err := os.Lstat(filepath.Join(f.root, "．．"))
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink)
	parentUnchanged()

	// Ordinary translated links still resolve to the file without the suffix.
	o, err := f.newObject("sub/link" + fs.LinkSuffix)
	require.NoError(t, err)
	assert.True(t, o.translatedLink)
	assert.Equal(t, filepath.Join(f.root, "sub", "link"), o.path)

	// A name which merely contains the suffix is a regular file.
	o, err = f.newObject("sub/link" + fs.LinkSuffix + ".txt")
	require.NoError(t, err)
	assert.False(t, o.translatedLink)
	assert.Equal(t, filepath.Join(f.root, "sub", "link"+fs.LinkSuffix+".txt"), o.path)

	// An encoding without Dot leaves ".." as a real ".." once the suffix
	// is gone, so the name is refused instead.
	require.ErrorIs(t, putFile(ctx, s, remote, "PWNED"), errLinkNameInvalid)
	_, err = s.MkdirMetadata(ctx, remote, metadata)
	require.NoError(t, err)
	parentUnchanged()

	// As is any other name which doesn't leave a file name once the
	// suffix is removed and the encoding applied.
	for _, name := range []string{
		remote,
		"sub/.." + fs.LinkSuffix,
		"sub/." + fs.LinkSuffix,
		"sub/．．" + fs.LinkSuffix,
		"sub/sub2/．．" + fs.LinkSuffix,
		"sub/．" + fs.LinkSuffix,
		"sub/" + fs.LinkSuffix,
		fs.LinkSuffix,
	} {
		_, err = s.newObject(name)
		assert.ErrorIs(t, err, errLinkNameInvalid, name)
		assert.True(t, fserrors.IsNoRetryError(err), name)
	}

	// The root check still applies to the name of the link.
	_, err = s.newObject("../link" + fs.LinkSuffix)
	require.ErrorIs(t, err, errPathEscapes)

	if runtime.GOOS == "windows" {
		// A backslash is a path separator on Windows, so an encoding
		// without BackSlash can hide ".." behind one.
		w := newLinksFs("win", "Slash,Dot")
		_, err = w.newObject(`sub\..` + fs.LinkSuffix)
		assert.ErrorIs(t, err, errLinkNameInvalid)
	}
}

// TestLinkSuffixListSkipsInvalidName checks that with --links a regular
// file whose name is just the suffix is reported as an error and skipped
// rather than failing the listing of its whole directory.
func TestLinkSuffixListSkipsInvalidName(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)
	when := fstest.Time("2001-02-03T04:05:06Z")
	r.WriteFile("sub/"+fs.LinkSuffix, "not a link", when)
	r.WriteFile("sub/file.txt", "hello", when)

	accounting.Stats(ctx).ResetErrors()
	entries, err := f.List(ctx, "sub")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "sub/file.txt", entries[0].Remote())
	assert.Equal(t, int64(1), accounting.Stats(ctx).GetErrors())
	accounting.Stats(ctx).ResetErrors()
}

// TestLinkSuffixDirectory checks that in --links mode a directory whose
// name ends in ".rclonelink" is an ordinary directory. Only files are
// translated into links, so the suffix must stay in its path rather
// than making it address a sibling.
func TestLinkSuffixDirectory(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	f := r.Flocal.(*Fs)
	linksMode(f)

	dir := "sub" + fs.LinkSuffix
	want := filepath.Join(f.root, dir)
	mtime := fstest.Time("2001-02-03T04:05:06Z")

	d, err := f.MkdirMetadata(ctx, dir, fs.Metadata{"mtime": mtime.Format(time.RFC3339Nano)})
	require.NoError(t, err)
	assert.Equal(t, want, d.(*Directory).path)
	fi, err := os.Lstat(want)
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
	assert.True(t, fi.ModTime().Equal(mtime), "metadata was not written to the directory")

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	got, ok := entries[0].(*Directory)
	require.True(t, ok)
	assert.Equal(t, dir, got.Remote())
	assert.Equal(t, want, got.path)
	assert.False(t, got.translatedLink)
}

func TestHashWithTypeNone(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "file.txt"
	r.WriteFile(filePath, "content", time.Now())
	f := r.Flocal.(*Fs)

	// Get the object
	o, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)

	// Test the hash is as we expect
	h, err := o.Hash(ctx, hash.None)
	require.Empty(t, h)
	require.NoError(t, err)
}

// Test hashes on updating an object
func TestHashOnUpdate(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "file.txt"
	when := time.Now()
	r.WriteFile(filePath, "content", when)
	f := r.Flocal.(*Fs)

	// Get the object
	o, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)

	// Test the hash is as we expect
	md5, err := o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "9a0364b9e99bb480dd25e1f0284c8555", md5)

	// Reupload it with different contents but same size and timestamp
	b := bytes.NewBufferString("CONTENT")
	src := object.NewStaticObjectInfo(filePath, when, int64(b.Len()), true, nil, f)
	err = o.Update(ctx, b, src)
	require.NoError(t, err)

	// Check the hash is as expected
	md5, err = o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "45685e95985e20822fb2538a522a5ccf", md5)
}

// Test the hash cached by Update matches a HashesOption hint passed by the caller
func TestHashOnUpdateWithHashOption(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "file.txt"
	when := time.Now()
	r.WriteFile(filePath, "x", when)
	f := r.Flocal.(*Fs)

	o, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)

	b := bytes.NewBufferString("content")
	src := object.NewStaticObjectInfo(filePath, when, int64(b.Len()), true, nil, f)
	options := []fs.OpenOption{&fs.HashesOption{Hashes: hash.NewHashSet(hash.MD5)}}
	require.NoError(t, o.Update(ctx, b, src, options...))

	gotContent, err := os.ReadFile(filepath.Join(f.root, filePath))
	require.NoError(t, err)
	assert.Equal(t, "content", string(gotContent))

	md5, err := o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "9a0364b9e99bb480dd25e1f0284c8555", md5)
}

// Test hashes on deleting an object
func TestHashOnDelete(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "file.txt"
	when := time.Now()
	r.WriteFile(filePath, "content", when)
	f := r.Flocal.(*Fs)

	// Get the object
	o, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)

	// Test the hash is as we expect
	md5, err := o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "9a0364b9e99bb480dd25e1f0284c8555", md5)

	// Delete the object
	require.NoError(t, o.Remove(ctx))

	// Test the hash cache is empty
	require.Nil(t, o.(*Object).hashes)

	// Test the hash returns an error
	_, err = o.Hash(ctx, hash.MD5)
	require.Error(t, err)
}

func TestMetadata(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "metafile.txt"
	when := time.Now()
	r.WriteFile(filePath, "metadata file contents", when)
	f := r.Flocal.(*Fs)

	// Set fs into "-l" / "--links" mode
	f.opt.TranslateSymlinks = true

	// Write a symlink to the file
	symlinkPath := "metafile-link.txt"
	osSymlinkPath := filepath.Join(f.root, symlinkPath)
	symlinkPath += fs.LinkSuffix
	require.NoError(t, os.Symlink(filePath, osSymlinkPath))
	symlinkModTime := fstest.Time("2002-02-03T04:05:10.123123123Z")
	require.NoError(t, lChtimes(osSymlinkPath, symlinkModTime, symlinkModTime))

	// Get the object
	obj, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)
	o := obj.(*Object)

	// Get the symlink object
	symlinkObj, err := f.NewObject(ctx, symlinkPath)
	require.NoError(t, err)
	symlinkO := symlinkObj.(*Object)

	// Record metadata for o
	oMeta, err := o.Metadata(ctx)
	require.NoError(t, err)

	// Test symlink first to check it doesn't mess up file
	t.Run("Symlink", func(t *testing.T) {
		testMetadata(t, r, symlinkO, symlinkModTime)
	})

	// Read it again
	oMetaNew, err := o.Metadata(ctx)
	require.NoError(t, err)

	// Check that operating on the symlink didn't change the file it was pointing to
	// See: https://github.com/rclone/rclone/security/advisories/GHSA-hrxh-9w67-g4cv
	assert.Equal(t, oMeta, oMetaNew, "metadata setting on symlink messed up file")

	// Now run the same tests on the file
	t.Run("File", func(t *testing.T) {
		testMetadata(t, r, o, when)
	})
}

func testMetadata(t *testing.T, r *fstest.Run, o *Object, when time.Time) {
	ctx := context.Background()
	whenRFC := when.Local().Format(time.RFC3339Nano)
	const dayLength = len("2001-01-01")

	f := r.Flocal.(*Fs)
	features := f.Features()

	var hasXID, hasAtime, hasBtime, canSetXattrOnLinks bool
	switch runtime.GOOS {
	case "darwin", "freebsd", "netbsd", "linux":
		hasXID, hasAtime, hasBtime = true, true, true
		canSetXattrOnLinks = runtime.GOOS != "linux"
	case "openbsd", "solaris":
		hasXID, hasAtime = true, true
	case "windows":
		hasAtime, hasBtime = true, true
	case "plan9", "js":
		// nada
	default:
		t.Errorf("No test cases for OS %q", runtime.GOOS)
	}

	assert.True(t, features.ReadMetadata)
	assert.True(t, features.WriteMetadata)
	assert.Equal(t, xattrSupported, features.UserMetadata)

	t.Run("Xattr", func(t *testing.T) {
		if !xattrSupported {
			t.Skip()
		}
		m, err := o.getXattr()
		require.NoError(t, err)
		assert.Nil(t, m)

		if !canSetXattrOnLinks && o.translatedLink {
			t.Skip("Skip remainder of test as can't set xattr on symlinks on this OS")
		}

		inM := fs.Metadata{
			"potato":  "chips",
			"cabbage": "soup",
		}
		err = o.setXattr(inM)
		require.NoError(t, err)

		m, err = o.getXattr()
		require.NoError(t, err)
		assert.NotNil(t, m)
		assert.Equal(t, inM, m)
	})

	checkTime := func(m fs.Metadata, key string, when time.Time) {
		t.Helper()
		mt, ok := o.parseMetadataTime(m, key)
		assert.True(t, ok)
		dt := mt.Sub(when)
		precision := time.Second
		assert.True(t, dt >= -precision && dt <= precision, fmt.Sprintf("%s: dt %v outside +/- precision %v want %v got %v", key, dt, precision, mt, when))
	}

	checkInt := func(m fs.Metadata, key string, base int) int {
		t.Helper()
		value, ok := o.parseMetadataInt(m, key, base)
		assert.True(t, ok)
		return value
	}

	t.Run("Read", func(t *testing.T) {
		m, err := o.Metadata(ctx)
		require.NoError(t, err)
		assert.NotNil(t, m)

		// All OSes have these
		checkInt(m, "mode", 8)
		checkTime(m, "mtime", when)

		assert.Equal(t, whenRFC[:dayLength], m["mtime"][:dayLength])

		if hasAtime && !o.translatedLink { // symlinks generally don't record atime
			checkTime(m, "atime", when)
		}
		if hasBtime && !o.translatedLink { // symlinks generally don't record btime
			checkTime(m, "btime", when)
		}
		if hasXID {
			checkInt(m, "uid", 10)
			checkInt(m, "gid", 10)
		}
	})

	t.Run("Write", func(t *testing.T) {
		newAtimeString := "2011-12-13T14:15:16.999999999Z"
		newAtime := fstest.Time(newAtimeString)
		newMtimeString := "2011-12-12T14:15:16.999999999Z"
		newMtime := fstest.Time(newMtimeString)
		newBtimeString := "2011-12-11T14:15:16.999999999Z"
		newBtime := fstest.Time(newBtimeString)
		newM := fs.Metadata{
			"mtime": newMtimeString,
			"atime": newAtimeString,
			"btime": newBtimeString,
			// Can't test uid, gid without being root
			"mode":   "0767",
			"potato": "wedges",
		}
		if !canSetXattrOnLinks && o.translatedLink {
			// Don't change xattr if not supported on symlinks
			delete(newM, "potato")
		}
		err := o.writeMetadata(newM)
		require.NoError(t, err)

		m, err := o.Metadata(ctx)
		require.NoError(t, err)
		assert.NotNil(t, m)

		mode := checkInt(m, "mode", 8)
		if runtime.GOOS != "windows" {
			expectedMode := 0767
			if o.translatedLink && runtime.GOOS == "linux" {
				expectedMode = 0777 // perms of symlinks always read as 0777 on linux
			}
			assert.Equal(t, expectedMode, mode&0777, fmt.Sprintf("mode wrong - expecting 0%o got 0%o", expectedMode, mode&0777))
		}

		checkTime(m, "mtime", newMtime)
		if hasAtime {
			checkTime(m, "atime", newAtime)
		}
		if haveSetBTime {
			checkTime(m, "btime", newBtime)
		}
		if xattrSupported && (canSetXattrOnLinks || !o.translatedLink) {
			assert.Equal(t, "wedges", m["potato"])
		}
	})
}

// Check that the setuid, setgid and sticky bits from "mode" metadata are
// stripped by default and only restored with --local-metadata-restore-special-bits.
//
// See: https://github.com/rclone/rclone/security/advisories/GHSA-945v-v9p3-v5xw
func TestMetadataSpecialBits(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "plan9", "js":
		t.Skip("mode metadata is not applied on this OS")
	}
	ctx := context.Background()
	r := fstest.NewRun(t)
	const filePath = "setuid.bin"
	r.WriteFile(filePath, "payload", time.Now())
	f := r.Flocal.(*Fs)

	obj, err := f.NewObject(ctx, filePath)
	require.NoError(t, err)
	o := obj.(*Object)
	osPath := filepath.Join(f.root, filePath)

	statMode := func() os.FileMode {
		t.Helper()
		fi, err := os.Stat(osPath)
		require.NoError(t, err)
		return fi.Mode()
	}

	// "40000755" is Go's os.FileMode layout for setuid|0755 - a value a real
	// unix st_mode can never produce, so it can only come from an
	// attacker-controlled source remote.
	const setuidMode = "40000755"

	t.Run("StrippedByDefault", func(t *testing.T) {
		require.NoError(t, os.Chmod(osPath, 0644))
		require.NoError(t, o.writeMetadataToFile(fs.Metadata{"mode": setuidMode}))
		mode := statMode()
		assert.Equal(t, os.FileMode(0755), mode.Perm())
		assert.Zero(t, mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky),
			fmt.Sprintf("special bits should be stripped by default, got %v", mode))
	})

	t.Run("RestoredWithFlag", func(t *testing.T) {
		f.opt.MetadataRestoreSpecial = true
		defer func() { f.opt.MetadataRestoreSpecial = false }()
		require.NoError(t, os.Chmod(osPath, 0644))
		require.NoError(t, o.writeMetadataToFile(fs.Metadata{"mode": setuidMode}))
		mode := statMode()
		assert.Equal(t, os.FileMode(0755), mode.Perm())
		assert.NotZero(t, mode&os.ModeSetuid,
			fmt.Sprintf("setuid bit should be restored with the flag, got %v", mode))
	})
}

func TestFilter(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	when := time.Now()
	r.WriteFile("included", "included file", when)
	r.WriteFile("excluded", "excluded file", when)
	f := r.Flocal.(*Fs)

	// Check set up for filtering
	assert.True(t, f.Features().FilterAware)

	// Add a filter
	ctx, fi := filter.AddConfig(ctx)
	require.NoError(t, fi.AddRule("+ included"))
	require.NoError(t, fi.AddRule("- *"))

	// Check listing without use filter flag
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	sort.Sort(entries)
	require.Equal(t, "[excluded included]", fmt.Sprint(entries))

	// Add user filter flag
	ctx = filter.SetUseFilter(ctx, true)

	// Check listing with use filter flag
	entries, err = f.List(ctx, "")
	require.NoError(t, err)
	sort.Sort(entries)
	require.Equal(t, "[included]", fmt.Sprint(entries))
}

func testFilterSymlink(t *testing.T, copyLinks bool) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	defer r.Finalise()
	when := time.Now()
	f := r.Flocal.(*Fs)

	// Create a file, a directory, a symlink to a file, a symlink to a directory and a dangling symlink
	r.WriteFile("included.file", "included file", when)
	r.WriteFile("included.dir/included.sub.file", "included sub file", when)
	require.NoError(t, os.Symlink("included.file", filepath.Join(r.LocalName, "included.file.link")))
	require.NoError(t, os.Symlink("included.dir", filepath.Join(r.LocalName, "included.dir.link")))
	require.NoError(t, os.Symlink("dangling", filepath.Join(r.LocalName, "dangling.link")))

	defer func() {
		// Reset -L/-l mode
		f.opt.FollowSymlinks = false
		f.opt.TranslateSymlinks = false
		f.lstat = os.Lstat
	}()
	if copyLinks {
		// Set fs into "-L" mode
		f.opt.FollowSymlinks = true
		f.opt.TranslateSymlinks = false
		f.lstat = os.Stat
	} else {
		// Set fs into "-l" mode
		f.opt.FollowSymlinks = false
		f.opt.TranslateSymlinks = true
		f.lstat = os.Lstat
	}

	// Check set up for filtering
	assert.True(t, f.Features().FilterAware)

	// Reset global error count
	accounting.Stats(ctx).ResetErrors()
	assert.Equal(t, int64(0), accounting.Stats(ctx).GetErrors(), "global errors found")

	// Add a filter
	ctx, fi := filter.AddConfig(ctx)
	require.NoError(t, fi.AddRule("+ included.file"))
	require.NoError(t, fi.AddRule("+ included.dir/**"))
	if copyLinks {
		require.NoError(t, fi.AddRule("+ included.file.link"))
		require.NoError(t, fi.AddRule("+ included.dir.link/**"))
	} else {
		require.NoError(t, fi.AddRule("+ included.file.link.rclonelink"))
		require.NoError(t, fi.AddRule("+ included.dir.link.rclonelink"))
	}
	require.NoError(t, fi.AddRule("- *"))

	// Check listing without use filter flag
	entries, err := f.List(ctx, "")
	require.NoError(t, err)

	if copyLinks {
		// Check 1 global errors one for each dangling symlink
		assert.Equal(t, int64(1), accounting.Stats(ctx).GetErrors(), "global errors found")
	} else {
		// Check 0 global errors as dangling symlink copied properly
		assert.Equal(t, int64(0), accounting.Stats(ctx).GetErrors(), "global errors found")
	}
	accounting.Stats(ctx).ResetErrors()

	sort.Sort(entries)
	if copyLinks {
		require.Equal(t, "[included.dir included.dir.link included.file included.file.link]", fmt.Sprint(entries))
	} else {
		require.Equal(t, "[dangling.link.rclonelink included.dir included.dir.link.rclonelink included.file included.file.link.rclonelink]", fmt.Sprint(entries))
	}

	// Add user filter flag
	ctx = filter.SetUseFilter(ctx, true)

	// Check listing with use filter flag
	entries, err = f.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), accounting.Stats(ctx).GetErrors(), "global errors found")

	sort.Sort(entries)
	if copyLinks {
		require.Equal(t, "[included.dir included.dir.link included.file included.file.link]", fmt.Sprint(entries))
	} else {
		require.Equal(t, "[included.dir included.dir.link.rclonelink included.file included.file.link.rclonelink]", fmt.Sprint(entries))
	}

	// Check listing through a symlink still works
	entries, err = f.List(ctx, "included.dir")
	require.NoError(t, err)
	assert.Equal(t, int64(0), accounting.Stats(ctx).GetErrors(), "global errors found")

	sort.Sort(entries)
	require.Equal(t, "[included.dir/included.sub.file]", fmt.Sprint(entries))
}

func TestFilterSymlinkCopyLinks(t *testing.T) {
	testFilterSymlink(t, true)
}

func TestFilterSymlinkLinks(t *testing.T) {
	testFilterSymlink(t, false)
}

func TestCopySymlink(t *testing.T) {
	skipIfNoSymlinks(t)
	ctx := context.Background()
	r := fstest.NewRun(t)
	defer r.Finalise()
	when := time.Now()
	f := r.Flocal.(*Fs)

	// Create a file and a symlink to it
	r.WriteFile("src/file.txt", "hello world", when)
	require.NoError(t, os.Symlink("file.txt", filepath.Join(r.LocalName, "src", "link.txt")))
	defer func() {
		// Reset -L/-l mode
		f.opt.FollowSymlinks = false
		f.opt.TranslateSymlinks = false
		f.lstat = os.Lstat
	}()

	// Set fs into "-l/--links" mode
	f.opt.FollowSymlinks = false
	f.opt.TranslateSymlinks = true
	f.lstat = os.Lstat

	// Create dst
	require.NoError(t, f.Mkdir(ctx, "dst"))

	// Do copy from src into dst
	src, err := f.NewObject(ctx, "src/link.txt.rclonelink")
	require.NoError(t, err)
	require.NotNil(t, src)
	dst, err := operations.Copy(ctx, f, nil, "dst/link.txt.rclonelink", src)
	require.NoError(t, err)
	require.NotNil(t, dst)

	// Test that we made a symlink and it has the right contents
	dstPath := filepath.Join(r.LocalName, "dst", "link.txt")
	linkContents, err := os.Readlink(dstPath)
	require.NoError(t, err)
	assert.Equal(t, "file.txt", linkContents)

	// Set fs into "-L/--copy-links" mode
	f.opt.FollowSymlinks = true
	f.opt.TranslateSymlinks = false
	f.lstat = os.Stat

	// Create dst
	require.NoError(t, f.Mkdir(ctx, "dst2"))

	// Do copy from src into dst
	src, err = f.NewObject(ctx, "src/link.txt")
	require.NoError(t, err)
	require.NotNil(t, src)
	dst, err = operations.Copy(ctx, f, nil, "dst2/link.txt", src)
	require.NoError(t, err)
	require.NotNil(t, dst)

	// Test that we made a NON-symlink and it has the right contents
	dstPath = filepath.Join(r.LocalName, "dst2", "link.txt")
	fi, err := os.Lstat(dstPath)
	require.NoError(t, err)
	assert.True(t, fi.Mode()&os.ModeSymlink == 0)
	want := fstest.NewItem("dst2/link.txt", "hello world", when)
	fstest.CompareItems(t, []fs.DirEntry{dst}, []fstest.Item{want}, nil, f.precision, "")

	// Test that copying a normal file also works
	dst, err = operations.Copy(ctx, f, nil, "dst2/file.txt", dst)
	require.NoError(t, err)
	require.NotNil(t, dst)
	want = fstest.NewItem("dst2/file.txt", "hello world", when)
	fstest.CompareItems(t, []fs.DirEntry{dst}, []fstest.Item{want}, nil, f.precision, "")
}

// TestCopyLinksLoop checks that -L/--copy-links follows a symlink to a
// sibling directory but skips symlinks which point to the directory
// being listed or one of its parents, as these would loop forever.
func TestCopyLinksLoop(t *testing.T) {
	skipIfNoSymlinks(t)
	dir := t.TempDir()

	// folder-A/link-to-B and folder-B/link-to-A point at each other
	// and folder-A/link-to-parent points at dir
	require.NoError(t, os.Mkdir(filepath.Join(dir, "folder-A"), 0700))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "folder-B"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "folder-A", "file-A"), []byte("A"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "folder-B", "file-B"), []byte("B"), 0600))
	require.NoError(t, os.Symlink(filepath.Join("..", "folder-B"), filepath.Join(dir, "folder-A", "link-to-B")))
	require.NoError(t, os.Symlink(filepath.Join("..", "folder-A"), filepath.Join(dir, "folder-B", "link-to-A")))
	require.NoError(t, os.Symlink("..", filepath.Join(dir, "folder-A", "link-to-parent")))

	wantRoot := []string{
		"folder-A",
		"folder-A/file-A",
		"folder-A/link-to-B",
		"folder-A/link-to-B/file-B",
		"folder-B",
		"folder-B/file-B",
		"folder-B/link-to-A",
		"folder-B/link-to-A/file-A",
	}
	for _, test := range []struct {
		name       string
		root       string
		exclude    string
		want       []string
		wantErrors int64
	}{{
		name: "Root",
		root: dir,
		want: wantRoot,
		// folder-A/link-to-parent, folder-A/link-to-B/link-to-A,
		// folder-B/link-to-A/link-to-B, folder-B/link-to-A/link-to-parent
		wantErrors: 4,
	}, {
		// link-to-parent points above the root of the Fs
		name: "SubDir",
		root: filepath.Join(dir, "folder-A"),
		want: []string{
			"file-A",
			"link-to-B",
			"link-to-B/file-B",
		},
		// link-to-parent, link-to-B/link-to-A
		wantErrors: 2,
	}, {
		// Excluded loops aren't reported
		name:    "Excluded",
		root:    dir,
		exclude: "link-to-parent/**",
		want:    wantRoot,
		// folder-A/link-to-B/link-to-A, folder-B/link-to-A/link-to-B
		wantErrors: 2,
	}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.exclude != "" {
				var fi *filter.Filter
				ctx, fi = filter.AddConfig(ctx)
				require.NoError(t, fi.AddRule("- "+test.exclude))
			}
			f, err := NewFs(ctx, "local", test.root, configmap.Simple{
				"copy_links": "true",
			})
			require.NoError(t, err)

			accounting.Stats(ctx).ResetErrors()
			defer accounting.Stats(ctx).ResetErrors()

			var got []string
			err = walk.ListR(ctx, f, "", false, -1, walk.ListAll, func(entries fs.DirEntries) error {
				for _, entry := range entries {
					got = append(got, entry.Remote())
				}
				// Stop a runaway listing rather than waiting for ELOOP
				if len(got) > 100 {
					return errors.New("too many entries - symlink loop not detected")
				}
				return nil
			})
			require.NoError(t, err)

			sort.Strings(got)
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantErrors, accounting.Stats(ctx).GetErrors(), "global errors found")
		})
	}

	// A single List reports and skips the link to a parent, but still
	// returns the link to a sibling
	t.Run("List", func(t *testing.T) {
		ctx := context.Background()
		f, err := NewFs(ctx, "local", dir, configmap.Simple{
			"copy_links": "true",
		})
		require.NoError(t, err)

		accounting.Stats(ctx).ResetErrors()
		defer accounting.Stats(ctx).ResetErrors()

		entries, err := f.List(ctx, "folder-A")
		require.NoError(t, err)
		var got []string
		for _, entry := range entries {
			got = append(got, entry.Remote())
		}
		sort.Strings(got)
		assert.Equal(t, []string{"folder-A/file-A", "folder-A/link-to-B"}, got)
		assert.Equal(t, int64(1), accounting.Stats(ctx).GetErrors(), "global errors found")
	})
}
