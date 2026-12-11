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

func TestOpenRestoreFirstError(t *testing.T) {
	errorBodies := map[string]string{
		"DeepArchive":        `<Error><Code>InvalidObjectState</Code><StorageClass>DEEP_ARCHIVE</StorageClass></Error>`,
		"IntelligentTiering": `<Error><Code>InvalidObjectState</Code><StorageClass>INTELLIGENT_TIERING</StorageClass><AccessTier>DEEP_ARCHIVE_ACCESS</AccessTier></Error>`,
		"FromObject":         `<Error><Code>InvalidObjectState</Code></Error>`,
		"Unknown":            `<Error><Code>InvalidObjectState</Code></Error>`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, errorBodies[path.Base(r.URL.Path)])
	}))
	defer server.Close()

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

	for _, test := range []struct {
		name         string
		storageClass *string
		want         string
	}{{
		name: "DeepArchive",
		want: "Object in DEEP_ARCHIVE, restore first",
	}, {
		name: "IntelligentTiering",
		want: "Object in INTELLIGENT_TIERING (DEEP_ARCHIVE_ACCESS tier), restore first",
	}, {
		name:         "FromObject",
		storageClass: aws.String("DEEP_ARCHIVE"),
		want:         "Object in DEEP_ARCHIVE, restore first",
	}, {
		name: "Unknown",
		want: "Object in GLACIER, restore first",
	}} {
		t.Run(test.name, func(t *testing.T) {
			o := &Object{fs: f, remote: test.name, storageClass: test.storageClass}
			_, err := o.Open(ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.want)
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

func TestListRepeatedToken(t *testing.T) {
	ctx := context.Background()

	listV2XML := func(key string, truncated bool, nextToken string) string {
		tok := ""
		if nextToken != "" {
			tok = "<NextContinuationToken>" + nextToken + "</NextContinuationToken>"
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket</Name><KeyCount>1</KeyCount><MaxKeys>1</MaxKeys>
  <IsTruncated>%t</IsTruncated>%s
  <Contents><Key>%s</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><Size>1</Size></Contents>
</ListBucketResult>`, truncated, tok, key)
	}

	listV1XML := func(key string, truncated bool, nextMarker string) string {
		marker := ""
		if nextMarker != "" {
			marker = "<NextMarker>" + nextMarker + "</NextMarker>"
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket</Name><MaxKeys>1</MaxKeys>
  <IsTruncated>%t</IsTruncated>%s
  <Contents><Key>%s</Key><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><Size>1</Size></Contents>
</ListBucketResult>`, truncated, marker, key)
	}

	listVersionsXML := func(key, versionID, modTime string, latest, truncated bool, nextKey, nextVersionID string, includeEmptyVersionID bool) string {
		markers := ""
		if nextKey != "" {
			markers += "<NextKeyMarker>" + nextKey + "</NextKeyMarker>"
		}
		if nextVersionID != "" {
			markers += "<NextVersionIdMarker>" + nextVersionID + "</NextVersionIdMarker>"
		} else if includeEmptyVersionID {
			markers += "<NextVersionIdMarker></NextVersionIdMarker>"
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket</Name><MaxKeys>1</MaxKeys>
  <IsTruncated>%t</IsTruncated>%s
  <Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest><LastModified>%s</LastModified><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><Size>1</Size></Version>
</ListVersionsResult>`, truncated, markers, key, versionID, latest, modTime)
	}

	newTestFs := func(t *testing.T, serverURL, extraOpts string) fs.Fs {
		t.Helper()
		f, err := fs.NewFs(ctx, fmt.Sprintf(":s3,provider=Other,endpoint='%s',access_key_id=key,secret_access_key=secret,force_path_style,no_check_bucket,list_chunk=1%s:bucket", serverURL, extraOpts))
		require.NoError(t, err)
		return f
	}

	t.Run("V2Repeated", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			if n == 2 {
				assert.Equal(t, "stuck-token", r.URL.Query().Get("continuation-token"))
			}
			if n > 2 {
				t.Errorf("unexpected request %d", n)
				http.Error(w, "loop guard", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(listV2XML("a", true, "stuck-token")))
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",list_version=2")
		_, err := f.List(ctx, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "repeated NextContinuationToken")
		assert.Equal(t, int32(2), requests.Load())
	})

	t.Run("V2FinalPageEchoesToken", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			switch requests.Add(1) {
			case 1:
				_, _ = w.Write([]byte(listV2XML("a", true, "tok1")))
			case 2:
				assert.Equal(t, "tok1", r.URL.Query().Get("continuation-token"))
				_, _ = w.Write([]byte(listV2XML("b", false, "tok1")))
			default:
				http.Error(w, "unexpected request", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",list_version=2")
		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		assert.Len(t, entries, 2)
		assert.Equal(t, int32(2), requests.Load())
	})

	t.Run("V1RepeatedURLEncoded", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			if n == 2 {
				assert.Equal(t, "a+b", r.URL.Query().Get("marker"))
			}
			if n > 2 {
				t.Errorf("unexpected request %d", n)
				http.Error(w, "loop guard", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(listV1XML("a%2Bb", true, "a%2Bb")))
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",list_version=1,list_url_encode=true")
		_, err := f.List(ctx, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "repeated Marker")
		assert.Equal(t, int32(2), requests.Load())
	})

	t.Run("V1FallbackURLEncodedNoDoubleDecode", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			switch requests.Add(1) {
			case 1:
				_, _ = w.Write([]byte(listV1XML("a%2Bb", true, "")))
			case 2:
				assert.Equal(t, "a+b", r.URL.Query().Get("marker"))
				_, _ = w.Write([]byte(listV1XML("c", false, "")))
			default:
				http.Error(w, "unexpected request", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",list_version=1,list_url_encode=true")
		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		require.Len(t, entries, 2)
		assert.Equal(t, "a+b", entries[0].Remote())
		assert.Equal(t, "c", entries[1].Remote())
		assert.Equal(t, int32(2), requests.Load())
	})

	t.Run("VersionsRepeated", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			if n == 2 {
				assert.Equal(t, "a+b", r.URL.Query().Get("key-marker"))
				assert.Equal(t, "v+1%25", r.URL.Query().Get("version-id-marker"))
			}
			if n > 2 {
				t.Errorf("unexpected request %d", n)
				http.Error(w, "loop guard", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(listVersionsXML("a%2Bb", "v+1%25", "2026-01-01T00:00:00.000Z", true, true, "a%2Bb", "v+1%25", false)))
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",versions,list_url_encode=true")
		_, err := f.List(ctx, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "repeated key and version ID markers")
		assert.Equal(t, int32(2), requests.Load())
	})

	t.Run("VersionsProgressAndOptionalVersionID", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			q := r.URL.Query()
			switch requests.Add(1) {
			case 1:
				_, _ = w.Write([]byte(listVersionsXML("a%2Bb", "v3", "2026-01-03T00:00:00.000Z", true, true, "a%2Bb", "", false)))
			case 2:
				assert.Equal(t, "a+b", q.Get("key-marker"))
				assert.False(t, q.Has("version-id-marker"))
				_, _ = w.Write([]byte(listVersionsXML("a%2Bb", "v2", "2026-01-02T00:00:00.000Z", false, true, "a%2Bb", "", true)))
			case 3:
				assert.Equal(t, "a+b", q.Get("key-marker"))
				assert.True(t, q.Has("version-id-marker"))
				assert.Equal(t, "", q.Get("version-id-marker"))
				_, _ = w.Write([]byte(listVersionsXML("a%2Bb", "v+1%25", "2026-01-01T00:00:00.000Z", false, true, "a%2Bb", "v+1%25", false)))
			case 4:
				assert.Equal(t, "a+b", q.Get("key-marker"))
				assert.Equal(t, "v+1%25", q.Get("version-id-marker"))
				_, _ = w.Write([]byte(listVersionsXML("c", "v1", "2026-01-01T00:00:00.000Z", true, false, "", "", false)))
			default:
				http.Error(w, "unexpected request", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",versions,list_url_encode=true")
		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		assert.Len(t, entries, 4)
		assert.Equal(t, int32(4), requests.Load())
	})

	t.Run("VersionsTruncatedEmptyKeyMarker", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n := requests.Add(1); n > 1 {
				t.Errorf("unexpected request %d", n)
				http.Error(w, "loop guard", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket</Name><MaxKeys>1</MaxKeys>
  <IsTruncated>true</IsTruncated><NextKeyMarker></NextKeyMarker>
  <Version><Key>a</Key><VersionId>v1</VersionId><IsLatest>true</IsLatest><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><Size>1</Size></Version>
</ListVersionsResult>`))
		}))
		defer server.Close()

		f := newTestFs(t, server.URL, ",versions")
		_, err := f.List(ctx, "")
		require.Error(t, err)
		assert.ErrorContains(t, err, "with no NextKeyMarker")
		assert.Equal(t, int32(1), requests.Load())
	})
}
