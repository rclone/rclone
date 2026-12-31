package bisync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopyCompleteResults(t *testing.T) {
	ctx, _ := fs.AddConfig(context.Background())
	root := t.TempDir()
	path1, path2 := filepath.Join(root, "path1"), filepath.Join(root, "path2")
	require.NoError(t, os.Mkdir(path1, 0o755))
	require.NoError(t, os.Mkdir(path2, 0o755))
	modtime := time.Date(2026, time.December, 31, 17, 0, 0, 0, time.UTC)
	file1 := filepath.Join(path1, "file")
	file2 := filepath.Join(path2, "file")
	oldModtime := modtime.Add(-time.Hour)
	require.NoError(t, os.WriteFile(file1, []byte("N1 v"), 0o644))
	require.NoError(t, os.Chtimes(file1, oldModtime, oldModtime))
	require.NoError(t, os.WriteFile(file2, []byte("N2 version"), 0o644))
	require.NoError(t, os.Chtimes(file2, modtime, modtime))

	fs1, err := fs.NewFs(ctx, path1)
	require.NoError(t, err)
	fs2, err := fs.NewFs(ctx, path2)
	require.NoError(t, err)
	src, err := fs1.NewObject(ctx, "file")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file1, []byte("N2 version"), 0o644))
	require.NoError(t, os.Chtimes(file1, modtime, modtime))
	dst, err := fs2.NewObject(ctx, "file")
	require.NoError(t, err)
	wantHash, err := dst.Hash(ctx, hash.MD5)
	require.NoError(t, err)

	b := &bisyncRun{
		fs1: fs1,
		fs2: fs2,
		opt: &Options{Compare: CompareOpt{
			Modtime:   true,
			Checksum:  true,
			HashType1: hash.MD5,
			HashType2: hash.MD5,
		}},
		queueOpt: bisyncQueueOpt{logger: operations.NewLoggerOpt()},
	}
	ctx = b.preCopy(ctx)
	loggerOpt := operations.GetLoggerOpt(ctx)
	require.NotNil(t, loggerOpt.CopyComplete)
	loggerOpt.CopyComplete(ctx, src, dst)

	results := ReadResults(b.queueOpt.logger.JSON)
	require.Len(t, results, 2)
	for _, result := range results {
		assert.EqualValues(t, len("N2 version"), result.Size)
		assert.True(t, modtime.Equal(result.Modtime), "got modtime %v, want %v", result.Modtime, modtime)
		assert.Equal(t, wantHash, result.Hash)
	}
}
