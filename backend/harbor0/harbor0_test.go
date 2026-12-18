// Test harbor0 filesystem interface
package harbor0_test

import (
	"testing"

	"github.com/rclone/rclone/backend/harbor0"
	"github.com/rclone/rclone/fstest/fstests"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestHarbor0:",
		NilObject:  (*harbor0.Object)(nil),
	})
}
