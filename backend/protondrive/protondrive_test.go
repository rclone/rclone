//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package protondrive_test

import (
	"testing"

	"github.com/rclone/rclone/backend/protondrive"
	"github.com/rclone/rclone/fstest/fstests"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestProtonDrive:",
		NilObject:  (*protondrive.Object)(nil),
	})
}
