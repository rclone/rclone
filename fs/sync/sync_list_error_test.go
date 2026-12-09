package sync

import (
	"context"
	"fmt"
	"os"
	"path"
	"runtime"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorListFs fails List on one directory and lists the rest normally.
type errorListFs struct {
	fs.Fs
	dir string
}

func (f *errorListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if dir == f.dir {
		return nil, fmt.Errorf("failed to open directory %q: permission denied", dir)
	}
	return f.Fs.List(ctx, dir)
}

// partialErrorListFs returns only file entries for dir, notes a listing
// error with RecordListError, and returns a nil error so a partial
// listing looks successful unless recorded errors are checked.
type partialErrorListFs struct {
	fs.Fs
	dir string
}

func (f *partialErrorListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, err := f.Fs.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	if dir != f.dir {
		return entries, nil
	}
	_ = accounting.RecordListError(ctx, fserrors.NoRetryError(fmt.Errorf("partial listing of %q failed", dir)))
	var partial fs.DirEntries
	for _, entry := range entries {
		if _, ok := entry.(fs.Object); ok {
			partial = append(partial, entry)
		}
	}
	return partial, nil
}

// TestSyncUnlistableSrcDir checks that a source directory which cannot
// be listed is not treated as empty. Files under the matching destination
// directory must be kept for --delete-during and --delete-before.
func TestSyncUnlistableSrcDir(t *testing.T) {
	for _, test := range []struct {
		mode string
		del  fs.DeleteMode
	}{
		{"during", fs.DeleteModeDuring},
		{"before", fs.DeleteModeBefore},
	} {
		t.Run(test.mode, func(t *testing.T) {
			t.Run("ListError", func(t *testing.T) {
				testSyncUnlistableSrcDir(t, test.del, false)
			})
			t.Run("PermissionDenied", func(t *testing.T) {
				if runtime.GOOS == "windows" {
					t.Skip("directory permissions do not deny listing")
				}
				testSyncUnlistableSrcDir(t, test.del, true)
			})
		})
	}
}

func testSyncUnlistableSrcDir(t *testing.T, mode fs.DeleteMode, permDenied bool) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.DeleteMode = mode
	r := fstest.NewRun(t)

	fileOK := r.WriteFile("ok/a", "1", t1)
	fileSrcZ := r.WriteFile("z/b", "2", t1)
	fileOld := r.WriteObject(ctx, "z/b", "old", t1)
	fileKeep := r.WriteObject(ctx, "z/sub/c", "keep", t1)

	checkDirTime := setDistinctDirModTime(ctx, t, r)

	accounting.GlobalStats().ResetCounters()

	fsrc := r.Flocal
	if permDenied {
		zPath := path.Join(r.LocalName, "z")
		t.Cleanup(func() {
			_ = os.Chmod(zPath, 0700)
		})
		require.NoError(t, os.Chmod(zPath, 0))
		fd, err := os.Open(zPath)
		if err == nil {
			_ = fd.Close()
			t.Skip("directory listing was not denied")
		}
	} else {
		fsrc = &errorListFs{Fs: r.Flocal, dir: "z"}
	}

	err := Sync(ctx, r.Fremote, fsrc, false)
	statsErr := accounting.GlobalStats().GetLastError()

	if permDenied {
		// The local backend counts the permission error and does not
		// return it, so Sync itself succeeds and the command fails
		// from the stats error. The copy pass of --delete-before still runs.
		require.NoError(t, err)
		require.Error(t, statsErr)
	} else {
		require.Error(t, err)
	}

	if permDenied {
		require.NoError(t, os.Chmod(path.Join(r.LocalName, "z"), 0700))
	}

	wantRemote := []fstest.Item{fileOld, fileKeep}
	// --delete-before stops after the delete pass when List returns an
	// error, so the readable file is not copied. A counted permission
	// error does not abort that second pass.
	if mode == fs.DeleteModeDuring || permDenied {
		wantRemote = append(wantRemote, fileOK)
	}
	r.CheckRemoteItems(t, wantRemote...)
	r.CheckLocalItems(t, fileOK, fileSrcZ)

	if checkDirTime {
		got := fstest.NewDirectory(ctx, t, r.Fremote, "z")
		fstest.AssertTimeEqualWithPrecision(t, "z", t1, got.ModTime(ctx), r.Fremote.Precision())
	}
}

// setDistinctDirModTime gives the source and destination copies of "z"
// different modtimes when the destination can store directory modtimes.
// It reports whether the test should check that the destination modtime
// was left alone.
func setDistinctDirModTime(ctx context.Context, t *testing.T, r *fstest.Run) bool {
	ft := r.Fremote.Features()
	// Directory modtimes on cloud remotes are not what this is checking.
	if !ft.IsLocal || r.Fremote.Precision() >= fs.ModTimeNotSupported {
		return false
	}
	if ft.DirSetModTime == nil && !ft.WriteDirSetModTime && ft.MkdirMetadata == nil {
		return false
	}
	_, err := operations.SetDirModTime(ctx, r.Flocal, nil, "z", t2)
	if err != nil {
		t.Logf("source directory modtime: %v", err)
		return false
	}
	_, err = operations.SetDirModTime(ctx, r.Fremote, nil, "z", t1)
	if err != nil {
		t.Logf("destination directory modtime: %v", err)
		return false
	}
	return true
}

// An empty source directory is a real listing and still deletes
// destination files that are not in the source.
func TestSyncDeleteDuringEmptySourceDir(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.DeleteMode = fs.DeleteModeDuring
	r := fstest.NewRun(t)

	require.NoError(t, r.Flocal.Mkdir(ctx, "empty"))
	r.WriteObject(ctx, "empty/old", "gone", t1)
	kept := r.WriteBoth(ctx, "ok/a", "1", t1)

	accounting.GlobalStats().ResetCounters()
	require.NoError(t, Sync(ctx, r.Fremote, r.Flocal, false))
	assert.False(t, accounting.GlobalStats().Errored())
	r.CheckRemoteItems(t, kept)
}

// TestSyncUnlistableSrcDirPartialListing checks that a recorded listing
// error still protects destination-only entries when the source returned
// some entries for that directory. Listed matches are still transferred.
func TestSyncUnlistableSrcDirPartialListing(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.DeleteMode = fs.DeleteModeDuring
	r := fstest.NewRun(t)

	fileOK := r.WriteFile("ok/a", "1", t1)
	fileSrcZ := r.WriteFile("z/b", "2", t1)
	fileSrcHidden := r.WriteFile("z/sub/hidden", "hidden", t1)
	r.WriteObject(ctx, "z/b", "old", t1)
	fileKeep := r.WriteObject(ctx, "z/sub/c", "keep", t1)

	accounting.GlobalStats().ResetCounters()
	fsrc := &partialErrorListFs{Fs: r.Flocal, dir: "z"}
	require.NoError(t, Sync(ctx, r.Fremote, fsrc, false))
	require.Error(t, accounting.GlobalStats().GetLastError())

	r.CheckRemoteItems(t, fileOK, fileSrcZ, fileKeep)
	r.CheckLocalItems(t, fileOK, fileSrcZ, fileSrcHidden)
}
