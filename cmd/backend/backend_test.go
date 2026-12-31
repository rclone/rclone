package backend

import (
	"fmt"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
)

func TestBackendInitError(t *testing.T) {
	for _, err := range []error{fs.ErrorIsFile, fmt.Errorf("object: %w", fs.ErrorIsFile)} {
		got := backendInitError("s3", "restore", err)
		require.ErrorIs(t, got, fs.ErrorIsFile)
		require.ErrorContains(t, got, "parent directory with --include")
	}
	require.Same(t, fs.ErrorIsFile, backendInitError("s3", "cleanup", fs.ErrorIsFile))
	require.Same(t, fs.ErrorIsFile, backendInitError("other", "restore", fs.ErrorIsFile))
	require.Same(t, fs.ErrorPermissionDenied, backendInitError("s3", "restore", fs.ErrorPermissionDenied))
}
