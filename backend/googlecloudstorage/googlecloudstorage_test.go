// Test GoogleCloudStorage filesystem interface

package googlecloudstorage_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/backend/googlecloudstorage"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestGoogleCloudStorage:",
		NilObject:  (*googlecloudstorage.Object)(nil),
	})
}

func TestIntegration2(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	name := "TestGoogleCloudStorage"
	fstests.Run(t, &fstests.Opt{
		RemoteName: name + ":",
		NilObject:  (*googlecloudstorage.Object)(nil),
		ExtraConfig: []fstests.ExtraConfigItem{
			{Name: name, Key: "directory_markers", Value: "true"},
		},
	})
}

// TestNewFsTrailingSlash checks that NewFs only looks for an object at
// the root when the root doesn't end in "/".
func TestNewFsTrailingSlash(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not Found"}}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	m := configmap.Simple{
		"anonymous": "true",
		"endpoint":  srv.URL + "/storage/v1/",
	}
	for _, test := range []struct {
		root     string
		requests int
	}{
		{root: "bucket/dir", requests: 1},
		{root: "bucket/dir/", requests: 0},
	} {
		t.Run(test.root, func(t *testing.T) {
			requests = nil
			f, err := googlecloudstorage.NewFs(ctx, "test", test.root, m)
			require.NoError(t, err)
			assert.Equal(t, "bucket/dir", f.Root())
			assert.Len(t, requests, test.requests)
		})
	}
}
