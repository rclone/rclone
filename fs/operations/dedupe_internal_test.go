package operations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDedupeRenameStats(t *testing.T) {
	ctx := accounting.WithStatsGroup(context.Background(), t.Name())
	f, err := mockfs.NewFs(ctx, "mock", "", nil)
	require.NoError(t, err)
	f.Features().Move = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
		if src.Remote() == "fail.txt" {
			return nil, errors.New("move failed")
		}
		return mockobject.New(remote), nil
	}
	accounting.Stats(ctx).ResetCounters()

	objs := []fs.Object{mockobject.New("a.txt"), mockobject.New("fail.txt"), mockobject.New("a.txt")}
	dedupeRename(ctx, f, "a.txt", objs, map[string][]fs.Object{})

	assert.Equal(t, int64(2), accounting.Stats(ctx).Renames(0))
}

func TestDedupeMergeDuplicateDirsStats(t *testing.T) {
	ctx := accounting.WithStatsGroup(context.Background(), t.Name())
	f, err := mockfs.NewFs(ctx, "mock", "", nil)
	require.NoError(t, err)
	f.Features().MergeDirs = func(ctx context.Context, dirs []fs.Directory) error {
		if dirs[0].Remote() == "fail" {
			return errors.New("merge failed")
		}
		return nil
	}
	f.Features().DirCacheFlush = func() {}
	accounting.Stats(ctx).ResetCounters()

	duplicates := func(name string, n int) (dirs []*dedupeDir) {
		for range n {
			dirs = append(dirs, &dedupeDir{dir: fs.NewDir(name, time.Time{})})
		}
		return dirs
	}
	err = dedupeMergeDuplicateDirs(ctx, f, [][]*dedupeDir{duplicates("a", 3), duplicates("fail", 2), duplicates("b", 2)})
	require.NoError(t, err)

	out, err := accounting.Stats(ctx).RemoteStats(true)
	require.NoError(t, err)
	assert.Equal(t, int64(3), out["mergedDirs"])
	assert.Contains(t, accounting.Stats(ctx).String(), "Merged dirs:            3")
}
