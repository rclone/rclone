//go:build !plan9

package list

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Check an archive which can't be read is counted as exactly one error
func TestArchiveListError(t *testing.T) {
	accounting.Start(context.Background())
	for _, test := range []struct {
		name     string
		contents string
		wantErr  string
	}{
		{"file.txt", "not an archive", "failed to open check file type"},
		{"file.gz", "\x1f\x8b\x08\x00not really", "not supported"},
		{"file.zip", "PK\x03\x04not really", "zip"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := accounting.WithStatsGroup(context.Background(), t.Name())
			f, err := mockfs.NewFs(ctx, "mock", "", nil)
			require.NoError(t, err)
			f.(*mockfs.Fs).AddObject(mockobject.New(test.name).WithContent([]byte(test.contents), mockobject.SeekModeNone))

			err = ArchiveList(ctx, f, test.name, listFile)
			require.ErrorContains(t, err, test.wantErr)
			assert.Equal(t, int64(1), accounting.Stats(ctx).GetErrors())

			// The error is recorded on the transfer
			transferred := accounting.Stats(ctx).Transferred()
			require.Len(t, transferred, 1)
			assert.ErrorContains(t, transferred[0].Error, test.wantErr)

			// The command counts the error too
			_ = fs.CountError(ctx, err)
			assert.Equal(t, int64(1), accounting.Stats(ctx).GetErrors())
		})
	}
}
