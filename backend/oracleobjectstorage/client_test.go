//go:build !plan9 && !solaris && !js

package oracleobjectstorage

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGzipEncoding checks the handling of objects stored with
// Content-Encoding: gzip.
//
// By default they should be downloaded as stored, not transparently
// decompressed by the Go runtime. With decompress set they should be
// decompressed on download with size and hash unknown.
func TestGzipEncoding(t *testing.T) {
	ctx := context.Background()

	// Gzip compressed test data served with Content-Encoding: gzip
	// as if it had been uploaded with that metadata set.
	plain := []byte("hello, world - some uncompressed data which is longer than the compressed version")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	compressed := buf.Bytes()
	compressedMd5 := md5.Sum(compressed)

	var gotAcceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-MD5", base64.StdEncoding.EncodeToString(compressedMd5[:]))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = w.Write(compressed)
	}))
	defer srv.Close()

	newFs := func(t *testing.T, extraConfig configmap.Simple) *Fs {
		m := configmap.Simple{
			"provider":  noAuth,
			"namespace": "test",
			"endpoint":  srv.URL,
		}
		maps.Copy(m, extraConfig)
		fsInfo, err := NewFs(ctx, "TestOOSGzip", "bucket", m)
		require.NoError(t, err)
		return fsInfo.(*Fs)
	}

	readObject := func(t *testing.T, f *Fs) ([]byte, *Object) {
		obj, err := f.NewObject(ctx, "test.gz")
		require.NoError(t, err)
		rc, err := obj.Open(ctx)
		require.NoError(t, err)
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		return body, obj.(*Object)
	}

	t.Run("Default", func(t *testing.T) {
		f := newFs(t, configmap.Simple{})
		body, obj := readObject(t, f)
		assert.Equal(t, "gzip", gotAcceptEncoding)
		assert.Equal(t, compressed, body)
		assert.Equal(t, int64(len(compressed)), obj.Size())
		md5sum, err := obj.Hash(ctx, hash.MD5)
		require.NoError(t, err)
		assert.Equal(t, hex.EncodeToString(compressedMd5[:]), md5sum)
	})

	t.Run("Decompress", func(t *testing.T) {
		f := newFs(t, configmap.Simple{"decompress": "true"})
		body, obj := readObject(t, f)
		assert.Equal(t, "gzip", gotAcceptEncoding)
		assert.Equal(t, plain, body)
		assert.Equal(t, int64(-1), obj.Size())
		md5sum, err := obj.Hash(ctx, hash.MD5)
		require.NoError(t, err)
		assert.Equal(t, "", md5sum)
	})
}

// serviceError is a minimal common.ServiceError for shouldRetry
type serviceError struct {
	status int
	code   string
}

func (e serviceError) Error() string           { return e.code }
func (e serviceError) GetHTTPStatusCode() int  { return e.status }
func (e serviceError) GetMessage() string      { return e.code }
func (e serviceError) GetCode() string         { return e.code }
func (e serviceError) GetOpcRequestID() string { return "" }

func TestShouldRetryServiceError(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		status int
		code   string
		want   bool
	}{
		{http.StatusConflict, "ConcurrentObjectUpdate", true},
		{http.StatusConflict, "BucketAlreadyExists", false},
		{http.StatusRequestTimeout, "RequestTimeout", true},
		{http.StatusNotFound, "ObjectNotFound", false},
	} {
		err := serviceError{status: test.status, code: test.code}
		retry, gotErr := shouldRetry(ctx, nil, err)
		assert.Equal(t, test.want, retry, test.code)
		assert.Equal(t, error(err), gotErr)
	}
}

func TestConcurrentRangeOpen(t *testing.T) {
	ctx := context.Background()
	data := strings.Repeat("0123456789", 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Unix(1000, 0), strings.NewReader(data))
	}))
	defer srv.Close()
	f, err := NewFs(ctx, "TestOOSRanges", "bucket", configmap.Simple{
		"provider": noAuth, "namespace": "test", "endpoint": srv.URL,
	})
	require.NoError(t, err)
	obj, err := f.NewObject(ctx, "file")
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), obj.Size())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 10 {
				start := int64(i * 100)
				rc, err := obj.Open(ctx, &fs.RangeOption{Start: start, End: start + 99})
				if !assert.NoError(t, err) {
					return
				}
				body, err := io.ReadAll(rc)
				assert.NoError(t, err)
				assert.NoError(t, rc.Close())
				assert.Equal(t, data[start:start+100], string(body))
				assert.Equal(t, int64(len(data)), obj.Size())
			}
		})
	}
	wg.Wait()
}

func TestOpenRangeMixedVersions(t *testing.T) {
	ctx := context.Background()
	const oldData = "AAAABBBB"
	const newData = "CCCCDDDD"
	tests := []struct {
		name        string
		getVersions []int
		versionID   string
		wantError   bool
	}{
		{name: "Mismatch", getVersions: []int{0, 1}, wantError: true},
		{name: "MatchingETagWithoutVersionID", getVersions: []int{0, 0}},
		{name: "MatchingVersionID", getVersions: []int{0, 0}, versionID: "v1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			getCount := 0
			var gotIfMatch, gotVersionIDs []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodHead:
					w.Header().Set("Content-Length", strconv.Itoa(len(oldData)))
					w.Header().Set("ETag", `"old"`)
					if test.versionID != "" {
						w.Header().Set("Version-Id", test.versionID)
					}
					w.Header().Set("Last-Modified", time.Unix(1000, 0).UTC().Format(http.TimeFormat))
				case http.MethodGet:
					gotIfMatch = append(gotIfMatch, r.Header.Get("If-Match"))
					gotVersionIDs = append(gotVersionIDs, r.URL.Query().Get("versionId"))
					data, etag := oldData, `"old"`
					if test.getVersions[getCount] == 1 {
						data, etag = newData, `"new"`
					}
					getCount++
					start, end := 0, 3
					if r.Header.Get("Range") == "bytes=4-7" {
						start, end = 4, 7
					}
					body := data[start : end+1]
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
					w.Header().Set("ETag", etag)
					if test.versionID != "" {
						w.Header().Set("Version-Id", test.versionID)
					}
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, body)
				}
			}))
			defer srv.Close()

			f, err := NewFs(ctx, "TestOOSMixedVersions", "bucket", configmap.Simple{
				"provider": noAuth, "namespace": "test", "endpoint": srv.URL,
			})
			require.NoError(t, err)
			obj, err := f.NewObject(ctx, "file")
			require.NoError(t, err)

			var parts []string
			for i, option := range []*fs.RangeOption{
				{Start: 0, End: 3},
				{Start: 4, End: 7},
			} {
				rc, err := obj.Open(ctx, option)
				if test.wantError && i == 1 {
					require.ErrorContains(t, err, "object version changed")
					break
				}
				require.NoError(t, err)
				body, err := io.ReadAll(rc)
				require.NoError(t, err)
				require.NoError(t, rc.Close())
				parts = append(parts, string(body))
			}
			if test.wantError {
				assert.Equal(t, []string{"AAAA"}, parts)
			} else {
				assert.Equal(t, oldData, strings.Join(parts, ""))
			}
			if test.versionID == "" {
				assert.Equal(t, []string{`"old"`, `"old"`}, gotIfMatch)
				assert.Equal(t, []string{"", ""}, gotVersionIDs)
			} else {
				assert.Equal(t, []string{"", ""}, gotIfMatch)
				assert.Equal(t, []string{test.versionID, test.versionID}, gotVersionIDs)
			}
		})
	}
}
