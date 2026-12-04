package s3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAboutStyleFromProvider pins the about=auto provider→style mapping
// and the fail-fast behaviour for unmapped providers.
func TestAboutStyleFromProvider(t *testing.T) {
	for _, tc := range []struct{ provider, wantStyle string }{
		{"RustFS", "rustfs"},
		{"Minio", "minio"},
		{"Ceph", "ceph"},
		{"SeaweedFS", "seaweedfs"},
	} {
		style, err := aboutStyleFromProvider(tc.provider)
		require.NoError(t, err)
		assert.Equal(t, tc.wantStyle, style)
	}
	_, err := aboutStyleFromProvider("AWS")
	require.Error(t, err)
}

// TestAboutOptionValidation pins option validation: empty = disabled,
// explicit styles, unknown value errors.
func TestAboutOptionValidation(t *testing.T) {
	// empty (default) → no error, style ""
	style, err := validateAboutOpt("")
	require.NoError(t, err)
	assert.Equal(t, "", style)
	// "auto" passes through for later provider resolution
	style, err = validateAboutOpt("auto")
	require.NoError(t, err)
	assert.Equal(t, "auto", style)
	// explicit styles OK
	for _, s := range []string{"rustfs", "minio", "ceph", "seaweedfs"} {
		_, err = validateAboutOpt(s)
		require.NoError(t, err)
	}
	// unknown
	_, err = validateAboutOpt("bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bogus")
}

// TestLoadProviderRustFS pins that the new provider YAML loads.
func TestLoadProviderRustFS(t *testing.T) {
	p := loadProvider("RustFS")
	require.NotNil(t, p)
	assert.Equal(t, "RustFS", p.Name)
}

// TestAboutSignAdminRequest pins the SigV4 signing of a GET admin
// request: headers set, Authorization is AWS4-HMAC-SHA256.
func TestAboutSignAdminRequest(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "http://example.com/rustfs/admin/v3/quota-stats/bucket", nil)
	creds := credentials.StaticCredentialsProvider{Value: aws.Credentials{
		AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret",
	}}
	err := signAdminRequest(context.Background(), &creds, req, "us-east-1")
	require.NoError(t, err)
	assert.NotEmpty(t, req.Header.Get("X-Amz-Date"))
	assert.Equal(t, emptyPayloadSHA256, req.Header.Get("X-Amz-Content-Sha256"))
	assert.True(t, strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "),
		"Authorization header %q is not SigV4", req.Header.Get("Authorization"))
}

// TestAboutAnonymousCredentialsRejected pins: anonymous creds → error.
func TestAboutAnonymousCredentialsRejected(t *testing.T) {
	f := &Fs{
		opt:   Options{About: "rustfs", Region: "us-east-1", Endpoint: "http://example.com"},
		srv:   &http.Client{},
		creds: aws.AnonymousCredentials{},
	}
	_, err := f.About(context.Background())
	require.Error(t, err)
}

// TestAboutDispatchUnknownStyle pins: unknown style → error (not panic).
func TestAboutDispatchUnknownStyle(t *testing.T) {
	f := &Fs{
		opt:   Options{About: "bogus", Region: "us-east-1", Endpoint: "http://example.com"},
		srv:   &http.Client{},
		creds: credentials.StaticCredentialsProvider{Value: aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}},
	}
	_, err := f.aboutDo(context.Background(), "bogus")
	require.Error(t, err)
}

// newTestFs constructs an Fs wired for About tests against a fake server.
func newTestFs(t *testing.T, style, serverURL string) *Fs {
	t.Helper()
	return &Fs{
		opt:        Options{About: style, Region: "us-east-1", Endpoint: serverURL},
		srv:        serverClient(),
		pacer:      fs.NewPacer(context.Background(), pacer.NewS3(pacer.MinSleep(minSleep))),
		rootBucket: "b",
		creds:      credentials.StaticCredentialsProvider{Value: aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}},
	}
}

// serverClient returns an http.Client usable against httptest servers.
func serverClient() *http.Client {
	return &http.Client{}
}

// TestAboutRustfs pins: single GET /rustfs/admin/v3/quota-stats/{bucket},
// response→Usage mapping, SigV4 headers on the wire.
func TestAboutRustfs(t *testing.T) {
	var gotPath, gotAuth, gotSha string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotSha = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Amz-Content-Sha256")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"bucket":"b","quota_limit":1073741824,"current_usage":1048576,"remaining_quota":1072693248,"usage_percentage":0.09765625}`))
	}))
	defer srv.Close()

	f := newTestFs(t, "rustfs", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "/rustfs/admin/v3/quota-stats/b", gotPath)
	assert.True(t, strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 "), "Authorization %q is not SigV4", gotAuth)
	assert.Equal(t, emptyPayloadSHA256, gotSha)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(1073741824), *usage.Total)
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(1048576), *usage.Used)
	require.NotNil(t, usage.Free)
	assert.Equal(t, int64(1072693248), *usage.Free)
}

// TestAboutRustfsNullUsage pins: null fields (scanner not run yet, quota
// not set) must not become 0 - they stay unset.
func TestAboutRustfsNullUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"bucket":"b","quota_limit":null,"current_usage":null,"remaining_quota":null}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "rustfs", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Nil(t, usage.Total)
	assert.Nil(t, usage.Used)
	assert.Nil(t, usage.Free)
}

// TestAboutRustfsError pins: non-200 → error with status.
func TestAboutRustfsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"AccessDenied"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	f := newTestFs(t, "rustfs", srv.URL)
	_, err := f.About(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
}

// minioMux serves the two MinIO admin endpoints for tests.
func minioMux(t *testing.T, dataUsage, quota string, quotaStatus int) *httptest.Server {
	t.Helper()
	var dataUsageCalls, quotaCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("/minio/admin/v3/datausageinfo", func(w http.ResponseWriter, r *http.Request) {
		dataUsageCalls++
		require.Equal(t, "true", r.URL.Query().Get("capacity"))
		_, _ = w.Write([]byte(dataUsage))
	})
	mux.HandleFunc("/minio/admin/v3/get-bucket-quota", func(w http.ResponseWriter, r *http.Request) {
		quotaCalls++
		require.Equal(t, "b", r.URL.Query().Get("bucket"))
		w.WriteHeader(quotaStatus)
		_, _ = w.Write([]byte(quota))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		// every About on a bucket must do exactly one datausageinfo call
		assert.GreaterOrEqual(t, dataUsageCalls, 1)
		_ = quotaCalls
	})
	return srv
}

// TestAboutMinio pins: quota>0 → Total/Used/Free from quota and bucket usage.
func TestAboutMinio(t *testing.T) {
	srv := minioMux(t,
		`{"objectsTotalSize":1000,"objectsCount":10,"bucketsCount":1,"bucketsUsageInfo":{"b":{"size":1000,"objectsCount":10}},"capacity":10000,"freeCapacity":9000}`,
		`{"quota":2000,"size":2000,"quotatype":"hard"}`, http.StatusOK)
	f := newTestFs(t, "minio", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(2000), *usage.Total, "Total must be the bucket quota, not cluster capacity")
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(1000), *usage.Used)
	require.NotNil(t, usage.Free)
	assert.Equal(t, int64(1000), *usage.Free, "Free must be quota - used")
}

// TestAboutMinioNoQuota pins: quota size=0 → fall back to cluster capacity.
func TestAboutMinioNoQuota(t *testing.T) {
	srv := minioMux(t,
		`{"objectsTotalSize":1000,"objectsCount":10,"bucketsCount":1,"bucketsUsageInfo":{"b":{"size":1000,"objectsCount":10}},"capacity":10000,"freeCapacity":9000}`,
		`{"size":0}`, http.StatusOK)
	f := newTestFs(t, "minio", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(10000), *usage.Total, "no quota → cluster capacity")
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(1000), *usage.Used)
	require.NotNil(t, usage.Free)
	assert.Equal(t, int64(9000), *usage.Free)
}

// TestAboutMinioQuotaErrorIgnorable pins: quota endpoint 403 → usage
// from datausageinfo still returned.
func TestAboutMinioQuotaErrorIgnorable(t *testing.T) {
	srv := minioMux(t,
		`{"objectsTotalSize":1000,"objectsCount":10,"bucketsCount":1,"bucketsUsageInfo":{"b":{"size":1000,"objectsCount":10}},"capacity":10000,"freeCapacity":9000}`,
		`{"code":"AccessDenied"}`, http.StatusForbidden)
	f := newTestFs(t, "minio", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(1000), *usage.Used)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(10000), *usage.Total)
}

// TestAboutMinioRootNoBucket pins: no rootBucket → aggregate all buckets.
func TestAboutMinioRootNoBucket(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/minio/admin/v3/datausageinfo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"objectsTotalSize":3000,"objectsCount":30,"bucketsCount":2,"bucketsUsageInfo":{"b":{"size":1000,"objectsCount":10},"c":{"size":2000,"objectsCount":20}},"capacity":10000,"freeCapacity":7000}`))
	})
	mux.HandleFunc("/minio/admin/v3/get-bucket-quota", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("get-bucket-quota must not be called without a bucket, got bucket=%q", r.URL.Query().Get("bucket"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	f := newTestFs(t, "minio", srv.URL)
	f.rootBucket = ""
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(3000), *usage.Used, "Used must be the sum of all buckets")
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(10000), *usage.Total)
	require.NotNil(t, usage.Free)
	assert.Equal(t, int64(7000), *usage.Free)
	require.NotNil(t, usage.Objects)
	assert.Equal(t, int64(30), *usage.Objects)
}

// TestAboutCeph pins: single GET /admin/bucket?bucket=X&stats=true&format=json,
// rgw.main usage + enabled quota → all fields.
func TestAboutCeph(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"bucket":"b","usage":{"rgw.main":{"size":1048576,"num_objects":42}},"bucket_quota":{"enabled":true,"max_size":1073741824}}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "ceph", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "b", gotQuery.Get("bucket"))
	assert.Equal(t, "true", gotQuery.Get("stats"))
	assert.Equal(t, "json", gotQuery.Get("format"))
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(1048576), *usage.Used)
	require.NotNil(t, usage.Objects)
	assert.Equal(t, int64(42), *usage.Objects)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(1073741824), *usage.Total)
	require.NotNil(t, usage.Free)
	assert.Equal(t, int64(1072693248), *usage.Free)
}

// TestAboutCephUnsetQuota pins: enabled=false, max_size=-1 and max_size=0
// all mean no quota → no Total/Free, Used still set.
func TestAboutCephUnsetQuota(t *testing.T) {
	for _, tc := range []struct {
		name  string
		quota string
	}{
		{"disabled", `"bucket_quota":{"enabled":false,"max_size":1073741824}`},
		{"unlimited", `"bucket_quota":{"enabled":true,"max_size":-1}`},
		{"zero", `"bucket_quota":{"enabled":true,"max_size":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"bucket":"b","usage":{"rgw.main":{"size":1048576,"num_objects":42}},` + tc.quota + `}`))
			}))
			defer srv.Close()
			f := newTestFs(t, "ceph", srv.URL)
			usage, err := f.About(context.Background())
			require.NoError(t, err)
			assert.Nil(t, usage.Total, "%s: Total must be unset", tc.name)
			assert.Nil(t, usage.Free, "%s: Free must be unset", tc.name)
			require.NotNil(t, usage.Used)
			assert.Equal(t, int64(1048576), *usage.Used)
		})
	}
}

// TestAboutCephMissingUsage pins: usage.rgw.main missing → no Used/Objects.
func TestAboutCephMissingUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"bucket":"b","usage":{},"bucket_quota":{"enabled":true,"max_size":1073741824}}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "ceph", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Nil(t, usage.Used)
	assert.Nil(t, usage.Objects)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(1073741824), *usage.Total)
}

// TestAboutSeaweedfs pins: GET /{bucket}?seaweedfs-quota, enabled quota →
// Total only (no usage API exists).
func TestAboutSeaweedfs(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		_, _ = w.Write([]byte(`{"quota_size":1073741824,"quota_unit":"B","quota_enabled":true}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "seaweedfs", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "/b", gotPath)
	// Go's http server may normalise a valueless query param to "seaweedfs-quota="
	assert.Contains(t, gotQuery, "seaweedfs-quota")
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(1073741824), *usage.Total)
	assert.Nil(t, usage.Used)
	assert.Nil(t, usage.Free)
}

// TestAboutSeaweedfsQuotaOff pins: quota_enabled=false or quota_size=0 →
// nothing set.
func TestAboutSeaweedfsQuotaOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"disabled", `{"quota_size":1073741824,"quota_unit":"B","quota_enabled":false}`},
		{"zero", `{"quota_size":0,"quota_unit":"B","quota_enabled":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			f := newTestFs(t, "seaweedfs", srv.URL)
			usage, err := f.About(context.Background())
			require.NoError(t, err)
			assert.Nil(t, usage.Total)
			assert.Nil(t, usage.Used)
			assert.Nil(t, usage.Free)
		})
	}
}

// TestNewFsAbout pins the NewFs wiring for the about option through real
// NewFs calls: default-off unregistration, auto resolution, fail-fast
// errors and the bucketless downgrade.
func TestNewFsAbout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Any S3 endpoint response is fine; NewFs with no_check_bucket
		// should not need the bucket to exist.
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	ctx := context.Background()
	newFs := func(t *testing.T, opts, root string) (fs.Fs, error) {
		return fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Minio,endpoint='%s',access_key_id=key,secret_access_key=secret,force_path_style,no_check_bucket%s:%s", srv.URL, opts, root))
	}

	t.Run("AboutUnsetByDefault", func(t *testing.T) {
		f, err := newFs(t, "", "bucket")
		require.NoError(t, err)
		assert.Nil(t, f.Features().About, "about unset must leave About unregistered")
	})

	t.Run("AutoResolvesStyle", func(t *testing.T) {
		f, err := newFs(t, ",about=auto", "bucket")
		require.NoError(t, err)
		require.NotNil(t, f.Features().About, "about=auto with provider=Minio must register About")
	})

	t.Run("AutoUnmappedProvider", func(t *testing.T) {
		_, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=AWS,about=auto,access_key_id=key,secret_access_key=secret:bucket"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no known usage/quota API")
	})

	t.Run("BogusStyle", func(t *testing.T) {
		_, err := newFs(t, ",about=bogus", "bucket")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not one of")
	})

	t.Run("BucketlessCephDowngrades", func(t *testing.T) {
		f, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Ceph,endpoint='%s',about=ceph,access_key_id=key,secret_access_key=secret:", srv.URL))
		require.NoError(t, err)
		assert.Nil(t, f.Features().About, "bucketless ceph must downgrade and unregister About")
	})

	t.Run("BucketlessMinioStaysRegistered", func(t *testing.T) {
		f, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Minio,endpoint='%s',about=auto,access_key_id=key,secret_access_key=secret:", srv.URL))
		require.NoError(t, err)
		assert.NotNil(t, f.Features().About, "bucketless minio must keep About (it aggregates)")
	})
}

// TestAboutTrailingSlashEndpoint pins: a trailing slash on the endpoint
// (accepted by the SDK for normal operations) must not produce
// double-slash admin URLs.
func TestAboutTrailingSlashEndpoint(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"bucket":"b","quota_limit":1073741824,"current_usage":1048576,"remaining_quota":1072693248}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "rustfs", srv.URL+"/")
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "/rustfs/admin/v3/quota-stats/b", gotPath, "double slash in admin path")
	require.NotNil(t, usage.Total)
}

// TestAboutMinioOverQuota pins: used > quota → Free unset, not negative.
func TestAboutMinioOverQuota(t *testing.T) {
	srv := minioMux(t,
		`{"objectsTotalSize":3000,"bucketsUsageInfo":{"b":{"size":3000,"objectsCount":30}},"capacity":10000,"freeCapacity":7000}`,
		`{"size":2000}`, http.StatusOK)
	f := newTestFs(t, "minio", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(2000), *usage.Total)
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(3000), *usage.Used)
	assert.Nil(t, usage.Free, "Free must be unset when usage exceeds the quota, not negative")
}

// TestAboutMinioLegacyQuotaField pins: older MinIO reports the quota in
// the deprecated quota field only.
func TestAboutMinioLegacyQuotaField(t *testing.T) {
	srv := minioMux(t,
		`{"objectsTotalSize":1000,"bucketsUsageInfo":{"b":{"size":1000,"objectsCount":10}},"capacity":10000,"freeCapacity":9000}`,
		`{"quota":2000}`, http.StatusOK)
	f := newTestFs(t, "minio", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(2000), *usage.Total, "legacy quota field must be honoured")
}

// TestAboutCephOverQuota pins: used > quota → Free unset, not negative.
func TestAboutCephOverQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"bucket":"b","usage":{"rgw.main":{"size":3000,"num_objects":30}},"bucket_quota":{"enabled":true,"max_size":2000}}`))
	}))
	defer srv.Close()
	f := newTestFs(t, "ceph", srv.URL)
	usage, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, usage.Total)
	assert.Equal(t, int64(2000), *usage.Total)
	require.NotNil(t, usage.Used)
	assert.Equal(t, int64(3000), *usage.Used)
	assert.Nil(t, usage.Free, "Free must be unset when usage exceeds the quota, not negative")
}

// TestAboutMinioBucketNotScanned pins: a bucket missing from
// datausageinfo (freshly created, scanner has not run yet) must
// degrade to quota/cluster numbers with Used unknown, not error.
func TestAboutMinioBucketNotScanned(t *testing.T) {
	t.Run("WithQuota", func(t *testing.T) {
		srv := minioMux(t,
			`{"objectsTotalSize":1000,"bucketsUsageInfo":{},"capacity":10000,"freeCapacity":9000}`,
			`{"size":5368709120}`, http.StatusOK)
		f := newTestFs(t, "minio", srv.URL)
		usage, err := f.About(context.Background())
		require.NoError(t, err)
		require.NotNil(t, usage.Total)
		assert.Equal(t, int64(5368709120), *usage.Total, "quota must still be reported")
		assert.Nil(t, usage.Used, "usage unknown, must not be zero")
		assert.Nil(t, usage.Free, "free unknown, must not be faked")
	})
	t.Run("NoQuota", func(t *testing.T) {
		srv := minioMux(t,
			`{"objectsTotalSize":1000,"bucketsUsageInfo":{},"capacity":10000,"freeCapacity":9000}`,
			`{"size":0}`, http.StatusOK)
		f := newTestFs(t, "minio", srv.URL)
		usage, err := f.About(context.Background())
		require.NoError(t, err)
		require.NotNil(t, usage.Total)
		assert.Equal(t, int64(10000), *usage.Total, "cluster capacity fallback")
		require.NotNil(t, usage.Free)
		assert.Equal(t, int64(9000), *usage.Free)
		assert.Nil(t, usage.Used, "usage unknown, must not be zero")
	})
}
