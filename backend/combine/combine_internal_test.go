package combine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdjustmentDo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "mountpoint/path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "wrongpath/to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.do(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

func TestAdjustmentUndo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "mountpoint/path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "wrongmountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.undo(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

func testBucketPrefix(t *testing.T) string {
	t.Helper()
	return strings.ReplaceAll(t.Name(), "/", "_")
}

func newTestMemoryUpstream(t *testing.T, name, bucket string) fs.Fs {
	t.Helper()
	ctx := context.Background()
	up, err := memory.NewFs(ctx, name, bucket, configmap.Simple{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = up.Features().ListR(ctx, "", func(entries fs.DirEntries) error {
			for _, e := range entries {
				if o, ok := e.(fs.Object); ok {
					_ = o.Remove(ctx)
				}
			}
			return nil
		})
		_ = up.Rmdir(ctx, "")
	})
	return up
}

func newTestCombine(upstreams map[string]fs.Fs) *Fs {
	f := &Fs{name: "combineTest", upstreams: make(map[string]*upstream, len(upstreams))}
	for dir, uFs := range upstreams {
		f.upstreams[dir] = &upstream{
			f:              uFs,
			parent:         f,
			dir:            dir,
			pathAdjustment: newAdjustment("", dir),
		}
	}
	return f
}

func putTestObject(t *testing.T, f fs.Fs, remote, content string) {
	t.Helper()
	_, err := f.Put(context.Background(), strings.NewReader(content), object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, nil))
	require.NoError(t, err)
}

func TestCopyMoveCrossUpstream(t *testing.T) {
	ctx := context.Background()
	prefix := testBucketPrefix(t)
	upA := newTestMemoryUpstream(t, "memA", prefix+"-A")
	upB := newTestMemoryUpstream(t, "memB", prefix+"-B")
	f := newTestCombine(map[string]fs.Fs{"dirA": upA, "dirB": upB})

	putTestObject(t, upA, "src.txt", "data")
	src, err := f.NewObject(ctx, "dirA/src.txt")
	require.NoError(t, err)

	_, err = f.Copy(ctx, src, "dirB/copy.txt")
	assert.ErrorIs(t, err, fs.ErrorCantCopy)
	_, err = f.Move(ctx, src, "dirB/move.txt")
	assert.ErrorIs(t, err, fs.ErrorCantMove)
	_, err = f.NewObject(ctx, "dirA/src.txt")
	assert.NoError(t, err)
}

func TestDirMoveCrossUpstream(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dirA, dirB := filepath.Join(base, "a"), filepath.Join(base, "b")
	require.NoError(t, os.MkdirAll(filepath.Join(dirA, "srcdir"), 0o700))
	require.NoError(t, os.MkdirAll(dirB, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "srcdir", "f.txt"), []byte("data"), 0o600))
	upA, err := local.NewFs(ctx, "localA", dirA, configmap.Simple{})
	require.NoError(t, err)
	upB, err := local.NewFs(ctx, "localB", dirB, configmap.Simple{})
	require.NoError(t, err)
	f := newTestCombine(map[string]fs.Fs{"dirA": upA, "dirB": upB})

	err = f.DirMove(ctx, f, "dirA/srcdir", "dirB/srcdir")
	assert.ErrorIs(t, err, fs.ErrorCantDirMove)

	ctxCfg, ci := fs.AddConfig(ctx)
	ci.ServerSideAcrossConfigs = true
	err = f.DirMove(ctxCfg, f, "dirA/srcdir", "dirB/srcdir")
	assert.ErrorIs(t, err, fs.ErrorCantDirMove)

	_, statErr := os.Stat(filepath.Join(dirA, "srcdir", "f.txt"))
	assert.NoError(t, statErr)
}

func TestCopyMoveDirMoveSameConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("CopyMove", func(t *testing.T) {
		prefix := testBucketPrefix(t)
		upA := newTestMemoryUpstream(t, "memSame", prefix+"-A")
		upB := newTestMemoryUpstream(t, "memSame", prefix+"-B")
		f := newTestCombine(map[string]fs.Fs{"dirA": upA, "dirB": upB})

		putTestObject(t, upA, "src.txt", "data")
		src, err := f.NewObject(ctx, "dirA/src.txt")
		require.NoError(t, err)

		copied, err := f.Copy(ctx, src, "dirB/copy.txt")
		require.NoError(t, err)
		assert.Equal(t, "dirB/copy.txt", copied.Remote())
		_, err = f.NewObject(ctx, "dirB/copy.txt")
		assert.NoError(t, err)

		moved, err := f.Move(ctx, src, "dirB/move.txt")
		require.NoError(t, err)
		assert.Equal(t, "dirB/move.txt", moved.Remote())
		_, err = f.NewObject(ctx, "dirB/move.txt")
		assert.NoError(t, err)
		_, err = f.NewObject(ctx, "dirA/src.txt")
		assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	})

	t.Run("DirMove", func(t *testing.T) {
		base := t.TempDir()
		dirA, dirB := filepath.Join(base, "a"), filepath.Join(base, "b")
		require.NoError(t, os.MkdirAll(filepath.Join(dirA, "srcdir"), 0o700))
		require.NoError(t, os.MkdirAll(dirB, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dirA, "srcdir", "f.txt"), []byte("data"), 0o600))
		upA, err := local.NewFs(ctx, "localSame", dirA, configmap.Simple{})
		require.NoError(t, err)
		upB, err := local.NewFs(ctx, "localSame", dirB, configmap.Simple{})
		require.NoError(t, err)
		f := newTestCombine(map[string]fs.Fs{"dirA": upA, "dirB": upB})

		require.NoError(t, f.DirMove(ctx, f, "dirA/srcdir", "dirB/srcdir"))
		_, statErr := os.Stat(filepath.Join(dirB, "srcdir", "f.txt"))
		assert.NoError(t, statErr)
		_, statErr = os.Stat(filepath.Join(dirA, "srcdir"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestCopyMoveServerSideAcrossConfigs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		useConfig  bool
		useFeature bool
	}{
		{name: "ConfigFlag", useConfig: true},
		{name: "DstFeature", useFeature: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.useConfig {
				var ci *fs.ConfigInfo
				ctx, ci = fs.AddConfig(ctx)
				ci.ServerSideAcrossConfigs = true
			}

			prefix := testBucketPrefix(t)
			upA := newTestMemoryUpstream(t, "memA", prefix+"-A")
			upB := newTestMemoryUpstream(t, "memB", prefix+"-B")
			if tc.useFeature {
				upB.Features().ServerSideAcrossConfigs = true
			}
			upLocal, err := local.NewFs(ctx, "localA", t.TempDir(), configmap.Simple{})
			require.NoError(t, err)

			f := newTestCombine(map[string]fs.Fs{
				"dirA":     upA,
				"dirB":     upB,
				"dirLocal": upLocal,
			})

			putTestObject(t, upA, "src.txt", "data")
			src, err := f.NewObject(ctx, "dirA/src.txt")
			require.NoError(t, err)

			copied, err := f.Copy(ctx, src, "dirB/copy.txt")
			require.NoError(t, err)
			assert.Equal(t, "dirB/copy.txt", copied.Remote())

			moved, err := f.Move(ctx, src, "dirB/move.txt")
			require.NoError(t, err)
			assert.Equal(t, "dirB/move.txt", moved.Remote())
			_, err = f.NewObject(ctx, "dirA/src.txt")
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)

			putTestObject(t, upLocal, "local.txt", "data")
			localSrc, err := f.NewObject(ctx, "dirLocal/local.txt")
			require.NoError(t, err)

			_, err = f.Copy(ctx, localSrc, "dirB/from-local-copy.txt")
			assert.ErrorIs(t, err, fs.ErrorCantCopy)
			_, err = f.Move(ctx, localSrc, "dirB/from-local-move.txt")
			assert.ErrorIs(t, err, fs.ErrorCantMove)
			_, err = f.NewObject(ctx, "dirLocal/local.txt")
			assert.NoError(t, err)
		})
	}
}

func TestMoveUseCopyTranslatesErrorCantCopy(t *testing.T) {
	ctx := context.Background()
	prefix := testBucketPrefix(t)
	upA := newTestMemoryUpstream(t, "memA", prefix+"-A")
	upB := newTestMemoryUpstream(t, "memB", prefix+"-B")
	require.Nil(t, upB.Features().Move)
	upB.Features().ServerSideAcrossConfigs = true
	upB.Features().Copy = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
		return nil, fs.ErrorCantCopy
	}
	f := newTestCombine(map[string]fs.Fs{"dirA": upA, "dirB": upB})

	putTestObject(t, upA, "src.txt", "data")
	src, err := f.NewObject(ctx, "dirA/src.txt")
	require.NoError(t, err)

	_, err = f.Move(ctx, src, "dirB/move.txt")
	assert.Equal(t, fs.ErrorCantMove, err)
	assert.NotErrorIs(t, err, fs.ErrorCantCopy)
	_, err = f.NewObject(ctx, "dirA/src.txt")
	assert.NoError(t, err)

	copyErr := errors.New("copy failed")
	upB.Features().Copy = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
		return nil, copyErr
	}
	_, err = f.Move(ctx, src, "dirB/move.txt")
	assert.ErrorIs(t, err, copyErr)
	assert.NotErrorIs(t, err, fs.ErrorCantMove)
	_, err = f.NewObject(ctx, "dirA/src.txt")
	assert.NoError(t, err)
}
