package mailru

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"github.com/rclone/rclone/backend/mailru/api"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/mailru/mrhash"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// TestUploadRetry checks that an upload from a seekable pooled buffer
// whose first attempt fails with a retriable error is retried with the
// full body rather than the drained reader.
func TestUploadRetry(t *testing.T) {
	content := bytes.Repeat([]byte("mailru"), 512)
	wantHash := mrhash.Sum(content)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if attempts.Add(1) == 1 {
			// Drop the connection so the client sees a retriable error
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
			return
		}
		assert.Equal(t, content, body, "retried upload should re-send the full body")
		_, _ = w.Write([]byte(hex.EncodeToString(wantHash) + "\n"))
	}))
	defer server.Close()

	ctx := context.Background()
	f := &Fs{
		srv:         rest.NewClient(server.Client()),
		source:      oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}),
		pacer:       fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(10*time.Millisecond))),
		shardURL:    server.URL,
		shardExpiry: time.Now().Add(time.Hour),
	}
	o := &Object{fs: f, remote: "remote"}

	rw := multipart.NewRW()
	defer func() { _ = rw.Close() }()
	_, err := rw.Write(content)
	require.NoError(t, err)

	gotHash, err := o.upload(ctx, rw, int64(len(content)))
	require.NoError(t, err)
	assert.Equal(t, wantHash, gotHash)
	assert.Equal(t, int32(2), attempts.Load(), "expected exactly one failed attempt and one retry")
}

// TestListM1Retry checks that a folder listing whose first answer is a
// transient error is retried, and that the retry names the folder again
// rather than sending an empty body. The bare 400 is what the server sends
// now and then for a folder that lists fine a moment later.
func TestListM1Retry(t *testing.T) {
	for _, first := range []struct {
		status int
		body   string
	}{
		{http.StatusBadRequest, `{"email":"user@mail.ru","body":{"home":{"value":"/dir","error":""}},"time":1,"status":400}`},
		{http.StatusBadGateway, `<html>502 Bad Gateway</html>`},
	} {
		t.Run(strconv.Itoa(first.status), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				assert.Equal(t, "home=%2Fdir", string(body), "every attempt must name the folder")
				if attempts.Add(1) == 1 {
					w.WriteHeader(first.status)
					_, _ = w.Write([]byte(first.body))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				var info api.FolderInfoResponse
				info.Body.Kind = "folder"
				info.Body.Count.Files = 1
				info.Body.List = []api.ListItem{{Kind: "file", Home: "/dir/file", Hash: strings.Repeat("00", mrhash.Size)}}
				require.NoError(t, json.NewEncoder(w).Encode(&info))
			}))
			defer server.Close()

			ctx := context.Background()
			f := &Fs{
				srv:    rest.NewClient(server.Client()).SetRoot(server.URL),
				source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}),
				pacer:  fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(10*time.Millisecond))),
			}
			f.srv.SetErrorHandler(errorHandler)

			var entries fs.DirEntries
			err := f.listM1(ctx, "/dir", 0, maxInt32, func(page fs.DirEntries) error {
				entries = append(entries, page...)
				return nil
			})
			require.NoError(t, err)
			assert.Len(t, entries, 1)
			assert.Equal(t, int32(2), attempts.Load(), "expected exactly one failed attempt and one retry")
		})
	}
}

// TestListM1No400RetryWithReason checks that a 400 that names its reason
// is still returned at once.
func TestListM1No400RetryWithReason(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"body":{"home":{"value":"/dir","error":"invalid"}},"status":400}`))
	}))
	defer server.Close()

	ctx := context.Background()
	f := &Fs{
		srv:    rest.NewClient(server.Client()).SetRoot(server.URL),
		source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}),
		pacer:  fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(10*time.Millisecond))),
	}
	f.srv.SetErrorHandler(errorHandler)

	err := f.listM1(ctx, "/dir", 0, maxInt32, func(fs.DirEntries) error { return nil })
	require.Error(t, err)
	assert.Equal(t, int32(1), attempts.Load())
}
