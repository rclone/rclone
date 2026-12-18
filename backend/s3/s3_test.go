// Test S3 filesystem interface
package s3

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/bucket"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func SetupS3Test(t *testing.T) (context.Context, *Options, *http.Client) {
	ctx, opt := context.Background(), new(Options)
	opt.Provider = "AWS"
	client := getClient(ctx, opt)
	return ctx, opt, client
}

// s3SecretTestHeaderNames is a deliberately literal copy of
// s3RedirectSecretHeaders: deriving the test inputs from the production list
// would make the redirect tests unable to detect a header missing from it.
// TestRedirectSecretHeadersMatchTestList keeps the two lists in sync.
var s3SecretTestHeaderNames = []string{
	"X-Amz-Security-Token",
	"X-Amz-S3session-Token",
	"Authorization",
	"ibm-service-instance-id",
	"X-Amz-Server-Side-Encryption-Customer-Algorithm",
	"X-Amz-Server-Side-Encryption-Customer-Key",
	"X-Amz-Server-Side-Encryption-Customer-Key-Md5",
	"X-Amz-Copy-Source-Server-Side-Encryption-Customer-Algorithm",
	"X-Amz-Copy-Source-Server-Side-Encryption-Customer-Key",
	"X-Amz-Copy-Source-Server-Side-Encryption-Customer-Key-Md5",
	"Referer",
}

// TestRedirectSecretHeadersMatchTestList fails when a header is added to
// s3RedirectSecretHeaders without a matching literal entry in
// s3SecretTestHeaderNames (or vice versa), so every stripped header stays
// covered by the redirect tests.
func TestRedirectSecretHeadersMatchTestList(t *testing.T) {
	assert.ElementsMatch(t, s3RedirectSecretHeaders, s3SecretTestHeaderNames)
}

// s3SecretTestHeaders assigns each header a distinct test value
func s3SecretTestHeaders() map[string]string {
	headers := make(map[string]string, len(s3SecretTestHeaderNames))
	for _, header := range s3SecretTestHeaderNames {
		headers[header] = "secret-" + header
	}
	return headers
}

func TestClientRemovesSecretHeadersOnCrossHostRedirect(t *testing.T) {
	ctx, _, client := SetupS3Test(t)
	secretHeaders := s3SecretTestHeaders()

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for header := range secretHeaders {
			assert.Empty(t, r.Header.Get(header), "%s should have been stripped", header)
		}
		assert.Equal(t, "date", r.Header.Get("X-Amz-Date"))
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectServer.Close()

	initialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectServer.URL, http.StatusTemporaryRedirect)
	}))
	defer initialServer.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, initialServer.URL, nil)
	require.NoError(t, err)
	for header, value := range secretHeaders {
		req.Header.Set(header, value)
	}
	req.Header.Set("X-Amz-Date", "date")

	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NoError(t, resp.Body.Close())
}

func TestClientDoesNotRestoreSecretHeadersAfterCrossHostRedirect(t *testing.T) {
	ctx, _, client := SetupS3Test(t)
	secretHeaders := s3SecretTestHeaders()

	assertStripped := func(r *http.Request) {
		for header := range secretHeaders {
			assert.Empty(t, r.Header.Get(header), "%s should have been stripped", header)
		}
		assert.Equal(t, "date", r.Header.Get("X-Amz-Date"))
	}

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/middle":
			assertStripped(r)
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/final":
			assertStripped(r)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer redirectServer.Close()

	initialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectServer.URL+"/middle", http.StatusTemporaryRedirect)
	}))
	defer initialServer.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, initialServer.URL, nil)
	require.NoError(t, err)
	for header, value := range secretHeaders {
		req.Header.Set(header, value)
	}
	req.Header.Set("X-Amz-Date", "date")

	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NoError(t, resp.Body.Close())
}

func TestClientKeepsSecretHeadersOnSameHostRedirect(t *testing.T) {
	ctx, _, client := SetupS3Test(t)
	secretHeaders := s3SecretTestHeaders()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
		case "/redirected":
			for header, value := range secretHeaders {
				assert.Equal(t, value, r.Header.Get(header), "%s should have been preserved", header)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	for header, value := range secretHeaders {
		req.Header.Set(header, value)
	}

	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NoError(t, resp.Body.Close())
}

// TestClientRemovesGeneratedRefererOnCrossHostRedirect checks that the
// Referer header net/http generates automatically when following a redirect -
// which for a presigned request carries the signed query string - is not
// forwarded to a different host. The same-host hop first proves the client
// really does generate the Referer, so the cross-host assertion can't pass
// vacuously.
func TestClientRemovesGeneratedRefererOnCrossHostRedirect(t *testing.T) {
	ctx, _, client := SetupS3Test(t)

	crossHostServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Referer"), "Referer should have been stripped on cross-host redirect")
		w.WriteHeader(http.StatusOK)
	}))
	defer crossHostServer.Close()

	var presignedURL string
	initialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bucket/object":
			http.Redirect(w, r, "/middle", http.StatusTemporaryRedirect)
		case "/middle":
			assert.Equal(t, presignedURL, r.Header.Get("Referer"), "client should generate a Referer holding the presigned URL")
			http.Redirect(w, r, crossHostServer.URL, http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	}))
	defer initialServer.Close()
	presignedURL = initialServer.URL + "/bucket/object?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=secret-signature"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presignedURL, nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NoError(t, resp.Body.Close())
}

func mustNewGet(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	return req
}

func TestS3CheckRedirectRejectsSchemeDowngrade(t *testing.T) {
	for _, test := range []struct {
		name string
		via  string
		req  string
	}{
		{"SameHostDowngrade", "https://bucket.example.com/", "http://bucket.example.com/redirected"},
		{"CrossHostDowngrade", "https://bucket.example.com/", "http://evil.example.com/redirected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := s3CheckRedirect(mustNewGet(t, test.req), []*http.Request{mustNewGet(t, test.via)})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "HTTPS to HTTP")
		})
	}
}

func TestClientStopsAfterTenRedirects(t *testing.T) {
	_, _, client := SetupS3Test(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	resp, err := client.Get(server.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped after 10 redirects")
}

func TestObjectNotFoundMapping(t *testing.T) {
	ctx, opt, client := SetupS3Test(t)
	gotHead, gotGet := false, false

	// Return 404 for all requests.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			gotHead = true
		case http.MethodGet:
			gotGet = true
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	opt.Endpoint = server.URL
	opt.ForcePathStyle = true
	opt.Region = "us-east-1"
	opt.AccessKeyID = "id"
	opt.SecretAccessKey = "secret"
	c, _, err := s3Connection(ctx, opt, client)
	require.NoError(t, err)

	f := &Fs{
		name:  "s3test",
		opt:   *opt,
		ctx:   ctx,
		c:     c,
		pacer: fs.NewPacer(ctx, pacer.NewS3(pacer.MinSleep(minSleep))),
		cache: bucket.NewCache(),
	}
	f.setRoot("bucket")

	// HEAD path: NewObject reads metadata via HeadObject.
	_, headErr := f.NewObject(ctx, "missing.txt")
	require.True(t, gotHead, "server should have received a HEAD request")
	assert.ErrorIs(t, headErr, fs.ErrorObjectNotFound)

	// GET path: Object.Open issues a GetObject.
	o := &Object{fs: f, remote: "missing.txt"}
	in, getErr := o.Open(ctx)
	if in != nil {
		_ = in.Close()
	}
	require.True(t, gotGet, "server should have received a GET request")
	assert.ErrorIs(t, getErr, fs.ErrorObjectNotFound)

	assert.Equal(t, headErr, getErr, "HeadObject and GetObject should map a 404 to the same error")
}

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	opt := &fstests.Opt{
		RemoteName:  "TestS3:",
		NilObject:   (*Object)(nil),
		TiersToTest: []string{"STANDARD"},
		ChunkedUpload: fstests.ChunkedUploadConfig{
			MinChunkSize: minChunkSize,
		},
	}
	// Test wider range of tiers on AWS
	if *fstest.RemoteName == "" || *fstest.RemoteName == "TestS3:" {
		opt.TiersToTest = []string{"STANDARD", "STANDARD_IA"}
	}
	fstests.Run(t, opt)

}

func TestIntegration2(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("skipping as -remote is set")
	}
	name := "TestS3"
	fstests.Run(t, &fstests.Opt{
		RemoteName:  name + ":",
		NilObject:   (*Object)(nil),
		TiersToTest: []string{"STANDARD", "STANDARD_IA"},
		ChunkedUpload: fstests.ChunkedUploadConfig{
			MinChunkSize: minChunkSize,
		},
		ExtraConfig: []fstests.ExtraConfigItem{
			{Name: name, Key: "directory_markers", Value: "true"},
		},
	})
}

func TestAWSDualStackOption(t *testing.T) {
	{
		// test enabled
		ctx, opt, client := SetupS3Test(t)
		opt.UseDualStack = true
		s3Conn, _, err := s3Connection(ctx, opt, client)
		require.NoError(t, err)
		assert.Equal(t, aws.DualStackEndpointStateEnabled, s3Conn.Options().EndpointOptions.UseDualStackEndpoint)
	}
	{
		// test default case
		ctx, opt, client := SetupS3Test(t)
		s3Conn, _, err := s3Connection(ctx, opt, client)
		require.NoError(t, err)
		assert.Equal(t, aws.DualStackEndpointStateDisabled, s3Conn.Options().EndpointOptions.UseDualStackEndpoint)
	}
}

func (f *Fs) SetUploadChunkSize(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setUploadChunkSize(cs)
}

func (f *Fs) SetUploadCutoff(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setUploadCutoff(cs)
}

func (f *Fs) SetCopyCutoff(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	return f.setCopyCutoff(cs)
}

var (
	_ fstests.SetUploadChunkSizer = (*Fs)(nil)
	_ fstests.SetUploadCutoffer   = (*Fs)(nil)
	_ fstests.SetCopyCutoffer     = (*Fs)(nil)
)

func TestParseRetainUntilDate(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name      string
		input     string
		wantErr   bool
		checkFunc func(t *testing.T, result time.Time)
	}{
		{
			name:    "RFC3339 date",
			input:   "2030-01-15T10:30:00Z",
			wantErr: false,
			checkFunc: func(t *testing.T, result time.Time) {
				expected, _ := time.Parse(time.RFC3339, "2030-01-15T10:30:00Z")
				assert.Equal(t, expected, result)
			},
		},
		{
			name:    "RFC3339 date with timezone",
			input:   "2030-06-15T10:30:00+02:00",
			wantErr: false,
			checkFunc: func(t *testing.T, result time.Time) {
				expected, _ := time.Parse(time.RFC3339, "2030-06-15T10:30:00+02:00")
				assert.Equal(t, expected, result)
			},
		},
		{
			name:    "duration days",
			input:   "365d",
			wantErr: false,
			checkFunc: func(t *testing.T, result time.Time) {
				expected := now.Add(365 * 24 * time.Hour)
				diff := result.Sub(expected)
				assert.Less(t, diff.Abs(), 2*time.Second, "result should be ~365 days from now")
			},
		},
		{
			name:    "duration hours",
			input:   "24h",
			wantErr: false,
			checkFunc: func(t *testing.T, result time.Time) {
				expected := now.Add(24 * time.Hour)
				diff := result.Sub(expected)
				assert.Less(t, diff.Abs(), 2*time.Second, "result should be ~24 hours from now")
			},
		},
		{
			name:    "duration minutes",
			input:   "30m",
			wantErr: false,
			checkFunc: func(t *testing.T, result time.Time) {
				expected := now.Add(30 * time.Minute)
				diff := result.Sub(expected)
				assert.Less(t, diff.Abs(), 2*time.Second, "result should be ~30 minutes from now")
			},
		},
		{
			name:    "invalid input",
			input:   "not-a-date",
			wantErr: true,
		},
		{
			name:    "empty input",
			input:   "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseRetainUntilDate(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.checkFunc != nil {
				tt.checkFunc(t, result)
			}
		})
	}
}

// newRestoreTestFs makes an Fs talking to a test server running handler
func newRestoreTestFs(t *testing.T, handler http.HandlerFunc) (context.Context, *Fs) {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, opt, client := SetupS3Test(t)
	opt.Endpoint = server.URL
	opt.ForcePathStyle = true
	opt.Region = "us-east-1"
	opt.AccessKeyID = "test-access-key"
	opt.SecretAccessKey = "test-secret-key"
	c, _, err := s3Connection(ctx, opt, client)
	require.NoError(t, err)
	f := &Fs{
		name:  "s3test",
		opt:   *opt,
		ctx:   ctx,
		c:     c,
		pacer: fs.NewPacer(ctx, pacer.NewS3(pacer.MinSleep(minSleep))),
		cache: bucket.NewCache(),
	}
	f.setRoot("bucket")
	return ctx, f
}

func TestOpenRestoreFirstError(t *testing.T) {
	errorBodies := map[string]string{
		"DeepArchive":        `<Error><Code>InvalidObjectState</Code><StorageClass>DEEP_ARCHIVE</StorageClass></Error>`,
		"IntelligentTiering": `<Error><Code>InvalidObjectState</Code><StorageClass>INTELLIGENT_TIERING</StorageClass><AccessTier>DEEP_ARCHIVE_ACCESS</AccessTier></Error>`,
		"FromObject":         `<Error><Code>InvalidObjectState</Code></Error>`,
		"Unknown":            `<Error><Code>InvalidObjectState</Code></Error>`,
	}
	var requests atomic.Int32
	ctx, f := newRestoreTestFs(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, errorBodies[path.Base(r.URL.Path)])
	})

	for _, test := range []struct {
		name         string
		storageClass *string
		notRestored  bool
		want         string
		wantRequests int32
	}{{
		name:         "DeepArchive",
		want:         "Object in DEEP_ARCHIVE, restore first",
		wantRequests: 1,
	}, {
		name:         "IntelligentTiering",
		want:         "Object in INTELLIGENT_TIERING (DEEP_ARCHIVE_ACCESS tier), restore first",
		wantRequests: 1,
	}, {
		name:         "FromObject",
		storageClass: aws.String("DEEP_ARCHIVE"),
		want:         "Object in DEEP_ARCHIVE, restore first",
		wantRequests: 1,
	}, {
		name:         "Unknown",
		want:         "Object in GLACIER, restore first",
		wantRequests: 1,
	}, {
		name:         "NotRestored",
		storageClass: aws.String("GLACIER"),
		notRestored:  true,
		want:         "Object in GLACIER, restore first",
		wantRequests: 0,
	}} {
		t.Run(test.name, func(t *testing.T) {
			requests.Store(0)
			o := &Object{fs: f, remote: test.name, storageClass: test.storageClass, notRestored: test.notRestored}
			_, err := o.Open(ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.want)
			assert.Equal(t, test.wantRequests, requests.Load())
		})
	}
}

func TestListRestoreStatus(t *testing.T) {
	const listing = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Name>bucket</Name><Prefix></Prefix><KeyCount>4</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>
<Contents><Key>archived</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"x"</ETag><Size>1</Size><StorageClass>GLACIER</StorageClass></Contents>
<Contents><Key>restoring</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"x"</ETag><Size>1</Size><StorageClass>DEEP_ARCHIVE</StorageClass><RestoreStatus><IsRestoreInProgress>true</IsRestoreInProgress></RestoreStatus></Contents>
<Contents><Key>restored</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"x"</ETag><Size>1</Size><StorageClass>GLACIER</StorageClass><RestoreStatus><IsRestoreInProgress>false</IsRestoreInProgress><RestoreExpiryDate>2026-12-21T00:00:00.000Z</RestoreExpiryDate></RestoreStatus></Contents>
<Contents><Key>standard</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"x"</ETag><Size>1</Size><StorageClass>STANDARD</StorageClass></Contents>
</ListBucketResult>`
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			var optionalAttributes string
			ctx, f := newRestoreTestFs(t, func(w http.ResponseWriter, r *http.Request) {
				optionalAttributes = r.Header.Get("X-Amz-Optional-Object-Attributes")
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, listing)
			})
			f.opt.ListRestoreStatus = fs.Tristate{Valid: true, Value: enabled}

			entries, err := f.List(ctx, "")
			require.NoError(t, err)
			notRestored := map[string]bool{}
			for _, entry := range entries {
				notRestored[entry.Remote()] = entry.(*Object).notRestored
			}
			if enabled {
				assert.Equal(t, "RestoreStatus", optionalAttributes)
				assert.Equal(t, map[string]bool{"archived": true, "restoring": true, "restored": false, "standard": false}, notRestored)
			} else {
				assert.Equal(t, "", optionalAttributes)
				assert.Equal(t, map[string]bool{"archived": false, "restoring": false, "restored": false, "standard": false}, notRestored)
			}
		})
	}
}

func TestHeadRestoreStatus(t *testing.T) {
	restoreHeaders := map[string]string{
		"archived":  "",
		"restoring": `ongoing-request="true"`,
		"restored":  `ongoing-request="false", expiry-date="Mon, 21 Dec 2026 00:00:00 GMT"`,
	}
	var gets atomic.Int32
	ctx, f := newRestoreTestFs(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		if restore := restoreHeaders[path.Base(r.URL.Path)]; restore != "" {
			w.Header().Set("X-Amz-Restore", restore)
		}
		w.Header().Set("X-Amz-Storage-Class", "GLACIER")
		w.Header().Set("Content-Length", "2")
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "ok")
		}
	})

	for _, test := range []struct {
		name     string
		enabled  bool
		wantErr  bool
		wantGets int32
	}{
		{name: "archived", enabled: true, wantErr: true, wantGets: 0},
		{name: "restoring", enabled: true, wantErr: true, wantGets: 0},
		{name: "restored", enabled: true, wantErr: false, wantGets: 1},
		{name: "archived", enabled: false, wantErr: false, wantGets: 1},
	} {
		t.Run(fmt.Sprintf("%s/enabled=%v", test.name, test.enabled), func(t *testing.T) {
			f.opt.ListRestoreStatus = fs.Tristate{Valid: true, Value: test.enabled}
			gets.Store(0)
			o, err := f.NewObject(ctx, test.name)
			require.NoError(t, err)
			in, err := o.Open(ctx)
			if test.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "Object in GLACIER, restore first")
			} else {
				require.NoError(t, err)
				require.NoError(t, in.Close())
			}
			assert.Equal(t, test.wantGets, gets.Load())
		})
	}
}

func TestHashCRC32C(t *testing.T) {
	const (
		md5sum = "acbd18db4cc2f85cedef654fccc4a4d8" // of "foo"
		crc32c = "cfc4ae1d"                         // of "foo", "z8SuHQ==" in base64
	)
	objects := []struct {
		name         string
		crc32c       string // x-amz-checksum-crc32c
		checksumType string // x-amz-checksum-type
		want         string
	}{
		{name: "absent", want: ""},
		{name: "composite", crc32c: "z8SuHQ==-2", checksumType: "COMPOSITE", want: ""},
		{name: "full", crc32c: "z8SuHQ==", checksumType: "FULL_OBJECT", want: crc32c},
		{name: "partcount", crc32c: "z8SuHQ==-2", want: ""},
		{name: "untyped", crc32c: "z8SuHQ==", want: crc32c},
	} // sorted as ListJSON sorts them
	sums, err := hash.Stream(strings.NewReader("foo"))
	require.NoError(t, err)
	require.Equal(t, crc32c, sums[hash.CRC32C], "the value read from S3 must equal the local crc32c")
	var (
		mu    sync.Mutex
		heads []string // the HEAD requests: "<key> <checksum mode>"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/bucket" {
			var contents strings.Builder
			for _, o := range objects {
				fmt.Fprintf(&contents, `<Contents><Key>%s</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"%s"</ETag><Size>3</Size></Contents>`, o.name, md5sum)
			}
			_, _ = fmt.Fprintf(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated>%s</ListBucketResult>`, contents.String())
			return
		}
		if r.Method != http.MethodHead {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		mode := r.Header.Get("X-Amz-Checksum-Mode")
		mu.Lock()
		heads = append(heads, path.Base(r.URL.Path)+" "+mode)
		mu.Unlock()
		for _, o := range objects {
			if "/bucket/"+o.name != r.URL.Path {
				continue
			}
			w.Header().Set("ETag", `"`+md5sum+`"`)
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("Content-Length", "3")
			if mode == "ENABLED" && o.crc32c != "" {
				w.Header().Set("X-Amz-Checksum-Crc32c", o.crc32c)
				if o.checksumType != "" {
					w.Header().Set("X-Amz-Checksum-Type", o.checksumType)
				}
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx := context.Background()
	newFs := func(t *testing.T, opts string) fs.Fs {
		f, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Other,endpoint='%s',access_key_id=key,secret_access_key=secret,force_path_style,no_check_bucket%s:bucket", server.URL, opts))
		require.NoError(t, err)
		return f
	}
	resetHeads := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := heads
		heads = nil
		return got
	}

	t.Run("Hashes", func(t *testing.T) {
		f := newFs(t, "")
		assert.Equal(t, hash.NewHashSet(hash.MD5), f.Hashes())
		assert.False(t, f.Features().SlowHash)
		f = newFs(t, ",hashes='md5,crc32c'")
		assert.Equal(t, hash.NewHashSet(hash.MD5, hash.CRC32C), f.Hashes())
		assert.False(t, f.Features().SlowHash)
		f = newFs(t, ",hashes=crc32c")
		assert.Equal(t, hash.NewHashSet(hash.CRC32C), f.Hashes())
		assert.True(t, f.Features().SlowHash)
		_, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Other,endpoint='%s',hashes=sha1:bucket", server.URL))
		assert.ErrorContains(t, err, "not supported")
	})

	t.Run("Hash", func(t *testing.T) {
		f := newFs(t, "")
		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		require.Len(t, entries, len(objects))
		resetHeads()
		for i, entry := range entries {
			o := entry.(fs.Object)
			require.Equal(t, objects[i].name, o.Remote())
			for range 2 {
				got, err := o.Hash(ctx, hash.CRC32C)
				require.NoError(t, err)
				assert.Equal(t, objects[i].want, got, o.Remote())
				got, err = o.Hash(ctx, hash.MD5)
				require.NoError(t, err)
				assert.Equal(t, md5sum, got)
			}
			// one HEAD with the checksum mode, then cached
			assert.Equal(t, []string{o.Remote() + " ENABLED"}, resetHeads())
		}
		_, err = entries[0].(fs.Object).Hash(ctx, hash.SHA1)
		assert.ErrorIs(t, err, hash.ErrUnsupported)
	})

	t.Run("ListJSON", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			opts      string
			noModTime bool
			heads     string // the checksum mode of the HEAD of each object, "-" for no HEAD
		}{
			{name: "MD5", noModTime: true, heads: "-"},
			{name: "MD5ModTime", heads: ""},
			{name: "CRC32C", opts: ",hashes='md5,crc32c'", noModTime: true, heads: "ENABLED"},
			// the HEAD reading the modification time reads the CRC32C too
			{name: "CRC32CModTime", opts: ",hashes='md5,crc32c'", heads: "ENABLED"},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newFs(t, test.opts)
				resetHeads()
				var items []*operations.ListJSONItem
				opt := &operations.ListJSONOpt{ShowHash: true, NoModTime: test.noModTime, NoMimeType: true}
				err := operations.ListJSON(ctx, f, "", opt, func(item *operations.ListJSONItem) error {
					items = append(items, item)
					return nil
				})
				require.NoError(t, err)
				require.Len(t, items, len(objects))
				var wantHeads []string
				for i, item := range items {
					require.Equal(t, objects[i].name, item.Path)
					assert.Equal(t, md5sum, item.Hashes["md5"])
					wantCRC32C := ""
					if test.opts != "" {
						wantCRC32C = objects[i].want
					}
					assert.Equal(t, wantCRC32C, item.Hashes["crc32c"], item.Path)
					if test.heads != "-" {
						wantHeads = append(wantHeads, item.Path+" "+test.heads)
					}
				}
				assert.ElementsMatch(t, wantHeads, resetHeads())
			})
		}
	})
}
