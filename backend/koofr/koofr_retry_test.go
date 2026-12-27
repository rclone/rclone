package koofr

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListRetriesTooManyRequests checks that 429 responses are retried
// rather than failing the directory listing straight away.
func TestListRetriesTooManyRequests(t *testing.T) {
	ctx := context.Background()
	var listCalls atomic.Int32
	failures := int32(3)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v2/mounts":
			_, _ = w.Write([]byte(`{"mounts":[{"id":"m1","isPrimary":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/files/info"):
			_, _ = w.Write([]byte(`{"name":"root","type":"dir"}`))
		case strings.HasSuffix(r.URL.Path, "/files/list"):
			if listCalls.Add(1) <= failures {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("<html><body><h1>429 Too Many Requests</h1></body></html>"))
				return
			}
			_, _ = w.Write([]byte(`{"files":[{"name":"a.txt","type":"file","size":1}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	f, err := NewFsFromOptions(ctx, "test", "", &Options{
		Endpoint: srv.URL,
		User:     "user",
		Password: obscure.MustObscure("pass"),
	})
	require.NoError(t, err)

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Equal(t, failures+1, listCalls.Load())
}

// newRetryTestFs returns an Fs connected to a fake Koofr server. The server
// has one file, a.txt, and passes uploads, downloads and other requests to
// handler, so each test can decide how those are answered.
func newRetryTestFs(t *testing.T, handler http.HandlerFunc) fs.Fs {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/mounts":
			_, _ = w.Write([]byte(`{"mounts":[{"id":"m1","isPrimary":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/files/info") && r.URL.Query().Get("path") == "/a.txt":
			_, _ = w.Write([]byte(`{"name":"a.txt","type":"file","size":3}`))
		case strings.HasSuffix(r.URL.Path, "/files/info"):
			_, _ = w.Write([]byte(`{"name":"root","type":"dir"}`))
		default:
			handler(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	f, err := NewFsFromOptions(context.Background(), "test", "", &Options{
		Endpoint: srv.URL,
		User:     "user",
		Password: obscure.MustObscure("pass"),
	})
	require.NoError(t, err)
	return f
}

// TestOpenAndRemoveRetryTooManyRequests checks that downloads and deletes
// are retried after a 429 response.
func TestOpenAndRemoveRetryTooManyRequests(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	f := newRetryTestFs(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("abc"))
		}
	})
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)

	in, err := o.Open(ctx)
	require.NoError(t, err)
	got, err := io.ReadAll(in)
	require.NoError(t, err)
	require.NoError(t, in.Close())
	assert.Equal(t, "abc", string(got))
	assert.Equal(t, int32(2), calls.Load())

	calls.Store(0)
	require.NoError(t, o.Remove(ctx))
	assert.Equal(t, int32(2), calls.Load())
}

// TestUploadTooManyRequests checks that an upload which gets a 429 response
// is sent only once, and returns an error which asks the caller to retry.
func TestUploadTooManyRequests(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	f := newRetryTestFs(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	o, err := f.NewObject(ctx, "a.txt")
	require.NoError(t, err)
	src := object.NewStaticObjectInfo("a.txt", time.Now(), 3, true, nil, nil)

	_, err = f.Put(ctx, bytes.NewBufferString("new"), src)
	assert.True(t, fserrors.IsRetryError(err), "Put returned %v", err)
	assert.Equal(t, int32(1), calls.Load())

	err = o.Update(ctx, bytes.NewBufferString("new"), src)
	assert.True(t, fserrors.IsRetryError(err), "Update returned %v", err)
	assert.Equal(t, int32(2), calls.Load())
}

// TestNetworkErrorsAreNotRetried checks that a broken connection is reported
// without going through all the low level retries.
func TestNetworkErrorsAreNotRetried(t *testing.T) {
	var calls atomic.Int32
	f := newRetryTestFs(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		panic(http.ErrAbortHandler)
	})
	_, err := f.List(context.Background(), "")
	require.Error(t, err)
	// net/http may resend a request itself if it used an idle connection
	assert.LessOrEqual(t, calls.Load(), int32(2))
}
