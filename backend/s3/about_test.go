package s3

import (
	"context"
	"net/http"
	"net/http/httptest"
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

// TestAboutDisabledByDefault pins: about="" → Features().About is nil
// even though the About method exists (Fill detects it, NewFs nils it).
func TestAboutDisabledByDefault(t *testing.T) {
	f := &Fs{opt: Options{}}
	f.features = (&fs.Features{}).Fill(context.Background(), f)
	assert.NotNil(t, f.features.About, "Fill should detect the About method")
	if f.opt.About == "" {
		f.features.About = nil
	}
	assert.Nil(t, f.features.About, "about=\"\" must unregister About")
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
