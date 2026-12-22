package sync

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueuedTransfers(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	r.Mkdir(ctx, r.Fremote)
	r.WriteFile("dir/file1", "hello", t1)
	r.WriteFile("file2", "hi", t1)
	file1, err := r.Flocal.NewObject(ctx, "dir/file1")
	require.NoError(t, err)
	file2, err := r.Flocal.NewObject(ctx, "file2")
	require.NoError(t, err)

	s, err := newSyncCopyMove(ctx, r.Fremote, r.Flocal, fs.DeleteModeOff, false, false, false, false)
	require.NoError(t, err)
	assert.Empty(t, s.queuedTransfers())

	require.True(t, s.toBeUploaded.Put(ctx, fs.ObjectPair{Src: file1}))
	// src == dst is a queued delete, not a transfer
	require.True(t, s.toBeUploaded.Put(ctx, fs.ObjectPair{Src: file2, Dst: file2}))

	assert.Equal(t, []accounting.QueuedTransfer{{
		Name:  "dir/file1",
		Size:  5,
		SrcFs: fs.ConfigString(r.Flocal),
		DstFs: fs.ConfigString(r.Fremote),
	}}, s.queuedTransfers())

	for _, remote := range []string{"dir/file1", "file2"} {
		pair, ok := s.toBeUploaded.Get(ctx)
		require.True(t, ok)
		assert.Equal(t, remote, pair.Src.Remote())
	}
	assert.Empty(t, s.queuedTransfers())
}
