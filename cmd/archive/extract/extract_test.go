//go:build !plan9

package extract

import (
	"context"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDestPath(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		dstDir   string
		expected string
		wantErr  bool
	}{
		{
			name:     "sanitized name returned",
			input:    "./subdir/file.txt",
			expected: "subdir/file.txt",
		},
		{
			name:     "joined onto destination directory",
			input:    "file.txt",
			dstDir:   "safe/prefix",
			expected: "safe/prefix/file.txt",
		},
		{
			name:     "archive root entry skipped",
			input:    "./",
			expected: "",
		},
		{
			name:    "leading dot-dot rejected",
			input:   "../etc/passwd",
			wantErr: true,
		},
		{
			name:    "interior dot-dot rejected with destination",
			input:   "dir/../../escaped.txt",
			dstDir:  "safe/prefix",
			wantErr: true,
		},
		{
			name:    "backslash dot-dot rejected",
			input:   `..\escaped.txt`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := destPath(tc.input, tc.dstDir)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, got)
		})
	}
}

// Check an archive which can't be read is counted as exactly one error
func TestArchiveExtractError(t *testing.T) {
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
			src, err := mockfs.NewFs(ctx, "mock", "", nil)
			require.NoError(t, err)
			src.(*mockfs.Fs).AddObject(mockobject.New(test.name).WithContent([]byte(test.contents), mockobject.SeekModeNone))
			dst, err := fs.NewFs(ctx, t.TempDir())
			require.NoError(t, err)

			err = ArchiveExtract(ctx, dst, "", src, test.name)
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
