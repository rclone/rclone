package memory

import (
	"context"
	"fmt"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/require"
)

var t1 = fstest.Time("2001-02-03T04:05:06.499999999Z")

// InternalTest dispatches all internal tests
func (f *Fs) InternalTest(t *testing.T) {
	t.Run("PurgeListDeadlock", func(t *testing.T) {
		testPurgeListDeadlock(t)
	})
}

// test that Purge fallback does not result in deadlock from concurrently listing and removing
func testPurgeListDeadlock(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRunIndividual(t)
	r.Mkdir(ctx, r.Fremote)
	r.Fremote.Features().Disable("Purge") // force fallback-purge

	// make a lot of files to prevent it from finishing too quickly
	for i := range 100 {
		dst := "file" + fmt.Sprint(i) + ".txt"
		r.WriteObject(ctx, dst, "hello", t1)
	}

	require.NoError(t, operations.Purge(ctx, r.Fremote, ""))
}

var _ fstests.InternalTester = (*Fs)(nil)

func TestListRRootDoesNotRepeatObjects(t *testing.T) {
	oldBuckets := buckets
	buckets = newBucketsInfo()
	defer func() { buckets = oldBuckets }()

	f := &Fs{}
	for _, bucketName := range []string{"bucket1", "bucket2"} {
		b := buckets.makeBucket(bucketName)
		b.objects["file.txt"] = &objectData{}
	}

	got := make(map[string]int)
	err := f.ListR(context.Background(), "", func(entries fs.DirEntries) error {
		for _, entry := range entries {
			got[entry.Remote()]++
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, got["bucket1/file.txt"])
	require.Equal(t, 1, got["bucket2/file.txt"])
}
