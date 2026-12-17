package operations_test

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/require"
)

// moveOrCopyFile used to look the destination up under the untransformed name
// and then write to the transformed one, so copyto/moveto deleted or
// overwrote whatever sat at the untransformed name (issue #10338).
func TestMoveFileWithNameTransformKeepsUntransformedDestination(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.NameTransform = []string{"prefix=p-"}
	r := fstest.NewRun(t)

	src := r.WriteFile("file.txt", "NEW", t1)
	r.WriteObjectTo(ctx, r.Fremote, "file.txt", "OLD", t1, false)

	err := operations.MoveFile(ctx, r.Fremote, r.Flocal, "file.txt", src.Path)
	require.NoError(t, err)

	r.CheckLocalItems(t)
	r.CheckRemoteItems(t,
		fstest.NewItem("file.txt", "OLD", t1),
		fstest.NewItem("p-file.txt", "NEW", t1),
	)
}

func TestCopyFileWithNameTransformKeepsUntransformedDestination(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.NameTransform = []string{"prefix=p-"}
	r := fstest.NewRun(t)

	src := r.WriteFile("file.txt", "NEW", t1)
	r.WriteObjectTo(ctx, r.Fremote, "file.txt", "OLD", t1, false)

	err := operations.CopyFile(ctx, r.Fremote, r.Flocal, "file.txt", src.Path)
	require.NoError(t, err)

	r.CheckLocalItems(t, src)
	r.CheckRemoteItems(t,
		fstest.NewItem("file.txt", "OLD", t1),
		fstest.NewItem("p-file.txt", "NEW", t1),
	)
}

// The destination is the transformed name, so an identical file there means
// nothing needs transferring and the untransformed name is left alone.
func TestCopyFileWithNameTransformComparesTransformedDestination(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.NameTransform = []string{"prefix=p-"}
	r := fstest.NewRun(t)

	src := r.WriteFile("file.txt", "NEW", t1)
	r.WriteObjectTo(ctx, r.Fremote, "file.txt", "OLD", t1, false)
	r.WriteObjectTo(ctx, r.Fremote, "p-file.txt", "NEW", t1, false)

	err := operations.CopyFile(ctx, r.Fremote, r.Flocal, "file.txt", src.Path)
	require.NoError(t, err)

	r.CheckLocalItems(t, src)
	r.CheckRemoteItems(t,
		fstest.NewItem("file.txt", "OLD", t1),
		fstest.NewItem("p-file.txt", "NEW", t1),
	)
}

// --ignore-existing is decided against the transformed destination too.
func TestCopyFileWithNameTransformIgnoreExisting(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.NameTransform = []string{"prefix=p-"}
	ci.IgnoreExisting = true
	r := fstest.NewRun(t)

	src := r.WriteFile("file.txt", "NEW", t1)
	r.WriteObjectTo(ctx, r.Fremote, "file.txt", "OLD", t1, false)
	r.WriteObjectTo(ctx, r.Fremote, "p-file.txt", "OLD", t1, false)

	err := operations.CopyFile(ctx, r.Fremote, r.Flocal, "file.txt", src.Path)
	require.NoError(t, err)

	r.CheckLocalItems(t, src)
	r.CheckRemoteItems(t,
		fstest.NewItem("file.txt", "OLD", t1),
		fstest.NewItem("p-file.txt", "OLD", t1),
	)
}

// TransformFile (convmv) renames a file in place; the destination name must
// be transformed once, not twice.
func TestTransformFileWithNameTransformTransformsOnce(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	ci.NameTransform = []string{"prefix=p-"}
	r := fstest.NewRun(t)

	r.WriteFile("file.txt", "NEW", t1)

	err := operations.TransformFile(ctx, r.Flocal, "file.txt")
	require.NoError(t, err)

	r.CheckLocalItems(t, fstest.NewItem("p-file.txt", "NEW", t1))
}
