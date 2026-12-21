package operations_test

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/transform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// copyto and moveto apply --name-transform to the destination, so every
// check about "the destination" must use the transformed name: the file at
// the untransformed name is neither overwritten nor deleted, a matching file
// there does not stand in for the real destination, and --ignore-existing
// looks at the transformed one (#10338).
func TestCopyMoveFileWithNameTransform(t *testing.T) {
	ctx := context.Background()
	ctx, ci := fs.AddConfig(ctx)
	require.NoError(t, transform.SetOptions(ctx, "prefix=p-"))
	defer func() { ci.NameTransform = nil }()

	r := fstest.NewRun(t)
	readRemote := func(t *testing.T, path string) string {
		obj, err := r.Fremote.NewObject(ctx, path)
		require.NoError(t, err)
		return fstests.ReadObject(ctx, t, obj, -1)
	}

	// moveto must not delete the file at the untransformed name.
	r.WriteObject(ctx, "file.txt", "OLD", t1)
	r.WriteFile("file.txt", "NEW", t2)
	require.NoError(t, operations.MoveFile(ctx, r.Fremote, r.Flocal, "file.txt", "file.txt"))
	assert.Equal(t, "OLD", readRemote(t, "file.txt"), "the untransformed destination is untouched")
	assert.Equal(t, "NEW", readRemote(t, "p-file.txt"), "the transformed destination holds the source")
	_, err := r.Flocal.NewObject(ctx, "file.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the source was moved")

	// copyto must still write the transformed destination when a matching
	// file sits at the untransformed name.
	r.WriteObject(ctx, "same.txt", "SAME", t1)
	r.WriteFile("same.txt", "SAME", t1)
	require.NoError(t, operations.CopyFile(ctx, r.Fremote, r.Flocal, "same.txt", "same.txt"))
	assert.Equal(t, "SAME", readRemote(t, "p-same.txt"), "the copy happens under the transformed name")

	// --ignore-existing looks at the transformed destination, not the
	// untransformed name: p-kept.txt exists, so the changed source is skipped.
	ci.IgnoreExisting = true
	defer func() { ci.IgnoreExisting = false }()
	r.WriteObject(ctx, "p-kept.txt", "KEPT", t1)
	r.WriteFile("kept.txt", "CHANGED", t2)
	require.NoError(t, operations.CopyFile(ctx, r.Fremote, r.Flocal, "kept.txt", "kept.txt"))
	assert.Equal(t, "KEPT", readRemote(t, "p-kept.txt"), "--ignore-existing skips the existing transformed destination")
}
