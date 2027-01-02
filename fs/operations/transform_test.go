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
	ci.IgnoreExisting = false

	// --immutable checks the transformed destination. A file at p-locked.txt
	// must stop both copyto and moveto with ErrorImmutableModified.
	ci.Immutable = true
	defer func() { ci.Immutable = false }()
	r.WriteObject(ctx, "p-locked.txt", "LOCKED", t1)
	r.WriteFile("locked.txt", "NEW", t2)
	err = operations.CopyFile(ctx, r.Fremote, r.Flocal, "locked.txt", "locked.txt")
	assert.ErrorIs(t, err, fs.ErrorImmutableModified, "--immutable must see the existing transformed destination")
	assert.Equal(t, "LOCKED", readRemote(t, "p-locked.txt"), "the immutable destination is untouched")
	_, err = r.Fremote.NewObject(ctx, "locked.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "copyto must not write the untransformed name")
	err = operations.MoveFile(ctx, r.Fremote, r.Flocal, "locked.txt", "locked.txt")
	assert.ErrorIs(t, err, fs.ErrorImmutableModified, "--immutable must block moveto over the transformed destination")
	assert.Equal(t, "LOCKED", readRemote(t, "p-locked.txt"), "the immutable destination is untouched by moveto")
	_, err = r.Flocal.NewObject(ctx, "locked.txt")
	require.NoError(t, err, "the refused move leaves the source in place")

	// A file only at the untransformed name is not the destination: it must
	// not block copyto or moveto and must be left alone.
	r.WriteObject(ctx, "immutable.txt", "OLD UNTRANSFORMED", t1)
	r.WriteFile("immutable.txt", "NEW COPY", t2)
	require.NoError(t, operations.CopyFile(ctx, r.Fremote, r.Flocal, "immutable.txt", "immutable.txt"))
	assert.Equal(t, "NEW COPY", readRemote(t, "p-immutable.txt"), "copyto writes the transformed destination")
	assert.Equal(t, "OLD UNTRANSFORMED", readRemote(t, "immutable.txt"), "the untransformed file does not block the copy")

	r.WriteObject(ctx, "free.txt", "OLD UNTRANSFORMED", t1)
	r.WriteFile("free.txt", "NEW MOVE", t2)
	require.NoError(t, operations.MoveFile(ctx, r.Fremote, r.Flocal, "free.txt", "free.txt"))
	assert.Equal(t, "NEW MOVE", readRemote(t, "p-free.txt"), "moveto writes the transformed destination")
	assert.Equal(t, "OLD UNTRANSFORMED", readRemote(t, "free.txt"), "the untransformed file does not block the move")
	_, err = r.Flocal.NewObject(ctx, "free.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the source was moved")
	ci.Immutable = false

	// --backup-dir moves the existing transformed destination into the backup
	// directory, not a file that happens to sit at the untransformed name.
	ci.BackupDir = r.FremoteName + "/backup"
	defer func() { ci.BackupDir = "" }()
	r.WriteObject(ctx, "p-report.txt", "OLD TRANSFORMED", t1)
	r.WriteObject(ctx, "report.txt", "UNTRANSFORMED", t1)
	r.WriteFile("report.txt", "NEW REPORT", t2)
	require.NoError(t, operations.CopyFile(ctx, r.Fremote, r.Flocal, "report.txt", "report.txt"))
	assert.Equal(t, "NEW REPORT", readRemote(t, "p-report.txt"), "copyto writes the transformed destination")
	assert.Equal(t, "OLD TRANSFORMED", readRemote(t, "backup/p-report.txt"), "copyto backs up the transformed destination")
	assert.Equal(t, "UNTRANSFORMED", readRemote(t, "report.txt"), "copyto leaves the untransformed file untouched")
	_, err = r.Fremote.NewObject(ctx, "backup/report.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the untransformed file was not backed up")

	r.WriteObject(ctx, "p-moved.txt", "OLD TRANSFORMED", t1)
	r.WriteObject(ctx, "moved.txt", "UNTRANSFORMED", t1)
	r.WriteFile("moved.txt", "NEW MOVED", t2)
	require.NoError(t, operations.MoveFile(ctx, r.Fremote, r.Flocal, "moved.txt", "moved.txt"))
	assert.Equal(t, "NEW MOVED", readRemote(t, "p-moved.txt"), "moveto writes the transformed destination")
	assert.Equal(t, "OLD TRANSFORMED", readRemote(t, "backup/p-moved.txt"), "moveto backs up the transformed destination")
	assert.Equal(t, "UNTRANSFORMED", readRemote(t, "moved.txt"), "moveto leaves the untransformed file untouched")
	_, err = r.Fremote.NewObject(ctx, "backup/moved.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the untransformed file was not backed up")
	_, err = r.Flocal.NewObject(ctx, "moved.txt")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the source was moved")
}
