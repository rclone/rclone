// Test GoogleCloudStorage filesystem interface

package googlecloudstorage_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rclone/rclone/backend/googlecloudstorage"
	"github.com/rclone/rclone/fs"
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

// testRequest is a request seen by newTestServer
type testRequest struct {
	path      string
	userAgent string
}

// newTestServer starts a server which acts as both the GCS endpoint and
// the token endpoint, and points application default credentials at it.
//
// The returned function returns the requests seen so far and forgets them.
func newTestServer(t *testing.T) (endpoint string, requests func() []testRequest) {
	var (
		mu   sync.Mutex
		seen []testRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, testRequest{path: r.URL.Path, userAgent: r.Header.Get("User-Agent")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			_, _ = io.WriteString(w, `{"access_token":"token","token_type":"Bearer","expires_in":3600}`)
		case strings.HasSuffix(r.URL.Path, "/o"):
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	credentials := filepath.Join(t.TempDir(), "credentials.json")
	err := os.WriteFile(credentials, []byte(`{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"refresh","token_uri":"`+srv.URL+`/token"}`), 0600)
	require.NoError(t, err)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentials)

	return srv.URL, func() []testRequest {
		mu.Lock()
		defer mu.Unlock()
		got := seen
		seen = nil
		return got
	}
}

// TestNewFsHTTPClient checks that the auth modes which build their
// own client use rclone's transport.
func TestNewFsHTTPClient(t *testing.T) {
	const userAgent = "rclone-gcs-test"
	endpoint, requests := newTestServer(t)
	ctx, ci := fs.AddConfig(context.Background())
	ci.UserAgent = userAgent

	for _, test := range []struct {
		name      string
		config    configmap.Simple
		wantToken bool
	}{
		{"access_token", configmap.Simple{"access_token": "token"}, false},
		{"env_auth", configmap.Simple{"env_auth": "true"}, true},
		{"default credentials", configmap.Simple{}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests()
			test.config["endpoint"] = endpoint
			// The object lookup makes NewFs send a request
			_, err := googlecloudstorage.NewFs(ctx, "TestGoogleCloudStorage", "bucket/dir", test.config)
			require.NoError(t, err)
			got := requests()
			require.NotEmpty(t, got)
			gotToken := false
			for _, req := range got {
				assert.Equal(t, userAgent, req.userAgent, req.path)
				gotToken = gotToken || req.path == "/token"
			}
			assert.Equal(t, test.wantToken, gotToken)
		})
	}
}

// TestNewFsDefaultCredentialsContext checks that the fallback to
// application default credentials can fetch a token after the
// context passed to NewFs is cancelled.
func TestNewFsDefaultCredentialsContext(t *testing.T) {
	endpoint, requests := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	f, err := googlecloudstorage.NewFs(ctx, "TestGoogleCloudStorage", "bucket", configmap.Simple{"endpoint": endpoint})
	require.NoError(t, err)
	cancel()
	_, err = f.List(context.Background(), "")
	require.NoError(t, err)
	assert.Contains(t, requests(), testRequest{path: "/token", userAgent: fs.GetConfig(ctx).UserAgent})
}
