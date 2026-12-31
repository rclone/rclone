package union

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	rclonesync "github.com/rclone/rclone/fs/sync"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MakeTestDirs makes directories in /tmp for testing
func MakeTestDirs(t *testing.T, n int) (dirs []string) {
	for i := 1; i <= n; i++ {
		dir := t.TempDir()
		dirs = append(dirs, dir)
	}
	return dirs
}

func (f *Fs) TestInternalReadOnly(t *testing.T) {
	if f.name != "TestUnionRO" {
		t.Skip("Only on RO union")
	}
	dir := "TestInternalReadOnly"
	ctx := context.Background()
	rofs := f.upstreams[len(f.upstreams)-1]
	assert.False(t, rofs.IsWritable())

	// Put a file onto the read only fs
	contents := random.String(50)
	file1 := fstest.NewItem(dir+"/file.txt", contents, time.Now())
	obj1 := fstests.PutTestContents(ctx, t, rofs, &file1, contents, true)

	// Check read from readonly fs via union
	o, err := f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(50), o.Size())

	// Now call Update on the union Object with new data
	contents2 := random.String(100)
	file2 := fstest.NewItem(dir+"/file.txt", contents2, time.Now())
	in := bytes.NewBufferString(contents2)
	src := object.NewStaticObjectInfo(file2.Path, file2.ModTime, file2.Size, true, nil, nil)
	err = o.Update(ctx, in, src)
	require.NoError(t, err)
	assert.Equal(t, int64(100), o.Size())

	// Check we read the new object via the union
	o, err = f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(100), o.Size())

	// Remove the object
	assert.NoError(t, o.Remove(ctx))

	// Check we read the old object in the read only layer now
	o, err = f.NewObject(ctx, file1.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(50), o.Size())

	// Remove file and dir from read only fs
	assert.NoError(t, obj1.Remove(ctx))
	assert.NoError(t, rofs.Rmdir(ctx, dir))
}

func (f *Fs) InternalTest(t *testing.T) {
	t.Run("ReadOnly", f.TestInternalReadOnly)
}

var _ fstests.InternalTester = (*Fs)(nil)

// This specifically tests a union of local which can Move but not
// Copy and :memory: which can Copy but not Move to makes sure that
// the resulting union can Move
func TestMoveCopy(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 1)
	fsString := fmt.Sprintf(":union,upstreams='%s :memory:bucket':", dirs[0])
	f, err := fs.NewFs(ctx, fsString)
	require.NoError(t, err)

	unionFs := f.(*Fs)
	fLocal := unionFs.upstreams[0].Fs
	fMemory := unionFs.upstreams[1].Fs

	if runtime.GOOS == "darwin" {
		// need to disable as this test specifically tests a local that can't Copy
		f.Features().Disable("Copy")
		fLocal.Features().Disable("Copy")
	}

	t.Run("Features", func(t *testing.T) {
		assert.NotNil(t, f.Features().Move)
		assert.Nil(t, f.Features().Copy)

		// Check underlying are as we are expect
		assert.NotNil(t, fLocal.Features().Move)
		assert.Nil(t, fLocal.Features().Copy)
		assert.Nil(t, fMemory.Features().Move)
		assert.NotNil(t, fMemory.Features().Copy)
	})

	// Put a file onto the local fs
	contentsLocal := random.String(50)
	fileLocal := fstest.NewItem("local.txt", contentsLocal, time.Now())
	_ = fstests.PutTestContents(ctx, t, fLocal, &fileLocal, contentsLocal, true)
	objLocal, err := f.NewObject(ctx, fileLocal.Path)
	require.NoError(t, err)

	// Put a file onto the memory fs
	contentsMemory := random.String(60)
	fileMemory := fstest.NewItem("memory.txt", contentsMemory, time.Now())
	_ = fstests.PutTestContents(ctx, t, fMemory, &fileMemory, contentsMemory, true)
	objMemory, err := f.NewObject(ctx, fileMemory.Path)
	require.NoError(t, err)

	fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

	t.Run("MoveLocal", func(t *testing.T) {
		fileLocal.Path = "local-renamed.txt"
		_, err := operations.Move(ctx, f, nil, fileLocal.Path, objLocal)
		require.NoError(t, err)
		fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

		// Check can retrieve object from union
		obj, err := f.NewObject(ctx, fileLocal.Path)
		require.NoError(t, err)
		assert.Equal(t, fileLocal.Size, obj.Size())

		// Check can retrieve object from underlying
		obj, err = fLocal.NewObject(ctx, fileLocal.Path)
		require.NoError(t, err)
		assert.Equal(t, fileLocal.Size, obj.Size())

		t.Run("MoveMemory", func(t *testing.T) {
			fileMemory.Path = "memory-renamed.txt"
			_, err := operations.Move(ctx, f, nil, fileMemory.Path, objMemory)
			require.NoError(t, err)
			fstest.CheckListing(t, f, []fstest.Item{fileLocal, fileMemory})

			// Check can retrieve object from union
			obj, err := f.NewObject(ctx, fileMemory.Path)
			require.NoError(t, err)
			assert.Equal(t, fileMemory.Size, obj.Size())

			// Check can retrieve object from underlying
			obj, err = fMemory.NewObject(ctx, fileMemory.Path)
			require.NoError(t, err)
			assert.Equal(t, fileMemory.Size, obj.Size())
		})
	})
}

func TestDirMoveExistingDestination(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	const oldContents = "old contents"
	const newContents = "new source contents"

	for _, test := range []struct {
		name        string
		dstUpstream int
		srcUpstream int
		dstFile     bool
		checkStale  bool
	}{
		{name: "DestinationOnFirstUpstream", dstUpstream: 0, srcUpstream: 1, dstFile: true, checkStale: true},
		{name: "DestinationOnSecondUpstream", dstUpstream: 1, srcUpstream: 0, dstFile: true},
		{name: "EmptyDestinationOnFirstUpstream", dstUpstream: 0, srcUpstream: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			dirs := MakeTestDirs(t, 2)
			upstreams := fmt.Sprintf("%s %s", dirs[0], dirs[1])

			fRoot, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':", upstreams))
			require.NoError(t, err)
			rootFs := fRoot.(*Fs)
			upstreamRoots := []string{
				rootFs.upstreams[0].RootFs.Root(),
				rootFs.upstreams[1].RootFs.Root(),
			}

			writeFile := func(upstream int, remote, contents string) {
				path := filepath.Join(upstreamRoots[upstream], remote)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
			}
			if test.dstFile {
				writeFile(test.dstUpstream, "dst/f", oldContents)
			} else {
				require.NoError(t, os.MkdirAll(filepath.Join(upstreamRoots[test.dstUpstream], "dst"), 0o755))
			}
			writeFile(test.srcUpstream, "src/f", newContents)

			fsrc, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':src", upstreams))
			require.NoError(t, err)
			fdst, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':dst", upstreams))
			require.NoError(t, err)
			if test.dstFile {
				err = fdst.Features().DirMove(ctx, fsrc, "", "f")
				require.ErrorIs(t, err, fs.ErrorDirExists)
			}
			err = fdst.Features().DirMove(ctx, fsrc, "", "")
			require.ErrorIs(t, err, fs.ErrorDirExists)

			err = rclonesync.MoveDir(ctx, fdst, fsrc, false, false)
			require.NoError(t, err)

			obj, err := fdst.NewObject(ctx, "f")
			require.NoError(t, err)
			contents, err := operations.ReadFile(ctx, obj)
			require.NoError(t, err)
			assert.Equal(t, newContents, string(contents))

			if test.checkStale {
				for _, upstreamRoot := range upstreamRoots {
					contents, err := os.ReadFile(filepath.Join(upstreamRoot, "dst", "f"))
					if err == nil {
						assert.NotEqual(t, oldContents, string(contents))
					} else {
						require.ErrorIs(t, err, os.ErrNotExist)
					}
				}
			}
		})
	}

	t.Run("NoDestination", func(t *testing.T) {
		ctx := context.Background()
		dirs := MakeTestDirs(t, 2)
		upstreams := fmt.Sprintf("%s %s", dirs[0], dirs[1])
		require.NoError(t, os.MkdirAll(filepath.Join(dirs[0], "src"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dirs[0], "src", "f"), []byte(newContents), 0o644))

		fsrc, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':src", upstreams))
		require.NoError(t, err)
		fdst, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':dst", upstreams))
		require.NoError(t, err)

		err = fdst.Features().DirMove(ctx, fsrc, "", "")
		require.NoError(t, err)
		obj, err := fdst.NewObject(ctx, "f")
		require.NoError(t, err)
		contents, err := operations.ReadFile(ctx, obj)
		require.NoError(t, err)
		assert.Equal(t, newContents, string(contents))
	})
}

type dirMoveErrorFs struct {
	fs.Fs
	listErr        error
	objectErr      error
	newObjectCalls int
}

func (f *dirMoveErrorFs) List(context.Context, string) (fs.DirEntries, error) {
	return nil, f.listErr
}

func (f *dirMoveErrorFs) NewObject(context.Context, string) (fs.Object, error) {
	f.newObjectCalls++
	return nil, f.objectErr
}

func TestDirMoveListError(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := context.Background()
	dirs := MakeTestDirs(t, 2)
	require.NoError(t, os.MkdirAll(filepath.Join(dirs[0], "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dirs[0], "src", "f"), []byte("source"), 0o644))
	upstreams := fmt.Sprintf("%s %s", dirs[0], dirs[1])

	fsrc, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':src", upstreams))
	require.NoError(t, err)
	fdst, err := fs.NewFs(ctx, fmt.Sprintf(":union,upstreams='%s':dst", upstreams))
	require.NoError(t, err)

	listErr := errors.New("destination list failed")
	objectErr := errors.New("destination object lookup failed")
	injected := &dirMoveErrorFs{
		Fs:        fdst.(*Fs).upstreams[0].Fs,
		listErr:   listErr,
		objectErr: objectErr,
	}
	fdst.(*Fs).upstreams[0].Fs = injected

	err = fdst.Features().DirMove(ctx, fsrc, "", "target")
	require.ErrorIs(t, err, listErr)
	assert.NotErrorIs(t, err, objectErr)
	assert.Equal(t, 1, injected.newObjectCalls)

	// With the root destination there is no file probe that could affect the result.
	err = fdst.Features().DirMove(ctx, fsrc, "", "")
	require.ErrorIs(t, err, listErr)
	assert.Equal(t, 1, injected.newObjectCalls)
	_, err = os.Stat(filepath.Join(dirs[0], "src", "f"))
	assert.NoError(t, err)
}
