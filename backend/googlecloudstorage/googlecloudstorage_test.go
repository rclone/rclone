// Test GoogleCloudStorage filesystem interface

package googlecloudstorage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/googlecloudstorage"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/storage/v1"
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

func TestObjectACL(t *testing.T) {
	for _, test := range []struct {
		name, objectACL, wantACL string
		bucketPolicyOnly         bool
	}{
		{name: "default", wantACL: "private"},
		{name: "explicit", objectACL: "publicRead", wantACL: "publicRead"},
		{name: "ignore", objectACL: "ignore"},
		{name: "bucketPolicyOnly", objectACL: "publicRead", bucketPolicyOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const objectJSON = `{"name":"file","size":"4","updated":"2026-01-01T00:00:00Z"}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				query := r.URL.Query()
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o"):
					http.Error(w, `{"error":{"code":404,"message":"Not found"}}`, http.StatusNotFound)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/b"):
					var bucket storage.Bucket
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&bucket))
					if test.bucketPolicyOnly {
						assert.NotNil(t, bucket.IamConfiguration)
						assert.False(t, query.Has("predefinedAcl"))
					} else {
						assert.Nil(t, bucket.IamConfiguration)
						assert.Equal(t, "private", query.Get("predefinedAcl"))
					}
					_, _ = fmt.Fprint(w, `{"name":"bucket"}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/o"):
					assert.Equal(t, test.wantACL != "", query.Has("predefinedAcl"))
					assert.Equal(t, test.wantACL, query.Get("predefinedAcl"))
					_, _ = fmt.Fprint(w, objectJSON)
				case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/rewriteTo/"):
					assert.Equal(t, test.wantACL != "", query.Has("destinationPredefinedAcl"))
					assert.Equal(t, test.wantACL, query.Get("destinationPredefinedAcl"))
					_, _ = fmt.Fprintf(w, `{"done":true,"resource":%s}`, objectJSON)
				case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/copyTo/"):
					assert.Equal(t, test.wantACL != "", query.Has("destinationPredefinedAcl"))
					assert.Equal(t, test.wantACL, query.Get("destinationPredefinedAcl"))
					_, _ = fmt.Fprint(w, objectJSON)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o/file"):
					_, _ = fmt.Fprint(w, objectJSON)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()

			ctx := context.Background()
			f, err := googlecloudstorage.NewFs(ctx, "test", "bucket", configmap.Simple{
				"anonymous":          "true",
				"endpoint":           server.URL + "/",
				"project_number":     "project",
				"object_acl":         test.objectACL,
				"bucket_policy_only": strconv.FormatBool(test.bucketPolicyOnly),
			})
			require.NoError(t, err)
			now := time.Now()
			src := object.NewStaticObjectInfo("file", now, 4, true, nil, f)
			obj, err := f.Put(ctx, strings.NewReader("test"), src)
			require.NoError(t, err)
			_, err = f.Features().Copy(ctx, obj, "copy")
			require.NoError(t, err)
			require.NoError(t, obj.SetModTime(ctx, now))
		})
	}
}
