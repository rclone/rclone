package drive

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResumableUploadRetry checks that a chunk which fails with a 5xx is
// retried successfully. The chunk buffer is pool-backed and implements
// io.Closer, so if it reaches the http transport unwrapped the transport
// closes it after the failed attempt, returning its pages to the pool, and
// the retry then reads a freed buffer.
func TestResumableUploadRetry(t *testing.T) {
	content := bytes.Repeat([]byte("resumable"), 512)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		assert.Equal(t, content, body, "retried chunk should re-send the full chunk")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fake-id","name":"remote"}`))
	}))
	defer server.Close()

	f := &Fs{
		pacer:  fs.NewPacer(context.Background(), pacer.NewGoogleDrive()),
		client: server.Client(),
	}
	f.opt.ChunkSize = fs.SizeSuffix(len(content))
	rx := &resumableUpload{
		f:             f,
		remote:        "remote",
		URI:           server.URL,
		Media:         bytes.NewReader(content),
		MediaType:     "application/octet-stream",
		ContentLength: int64(len(content)),
	}
	info, err := rx.Upload(context.Background())
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "fake-id", info.Id)
	assert.Equal(t, int32(2), attempts.Load(), "expected exactly one failed attempt and one retry")
}

// TestResumableUploadPartialCommit checks that when the server commits
// only part of a chunk (308 with a short Range), the rest of the chunk is
// resent from the committed offset.
func TestResumableUploadPartialCommit(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 300) // one 3000 byte chunk
	var received []byte
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		n := calls.Add(1)
		if n == 1 {
			assert.Equal(t, "bytes 0-2999/3000", r.Header.Get("Content-Range"))
			// commit only the first 1000 bytes
			received = append(received, body[:1000]...)
			w.Header().Set("Range", "bytes=0-999")
			w.WriteHeader(statusResumeIncomplete)
			return
		}
		assert.Equal(t, "bytes 1000-2999/3000", r.Header.Get("Content-Range"), "should resume after the committed bytes")
		received = append(received, body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fake-id","name":"remote"}`))
	}))
	defer server.Close()

	f := &Fs{
		pacer:  fs.NewPacer(context.Background(), pacer.NewGoogleDrive()),
		client: server.Client(),
	}
	f.opt.ChunkSize = fs.SizeSuffix(len(content))
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}
	info, err := rx.Upload(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "fake-id", info.Id)
	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, content, received, "server should end up with the whole file exactly once")
}

// TestResumableUploadMultiChunkFullCommit checks the normal multi-chunk
// path is unchanged: each 308 commits the whole chunk.
func TestResumableUploadMultiChunkFullCommit(t *testing.T) {
	content := bytes.Repeat([]byte("abcdefghij"), 250) // 2500 bytes, chunks of 1000
	var received []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		received = append(received, body...)
		if len(received) < len(content) {
			w.Header().Set("Range", "bytes=0-"+strconv.Itoa(len(received)-1))
			w.WriteHeader(statusResumeIncomplete)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fake-id"}`))
	}))
	defer server.Close()
	f := &Fs{pacer: fs.NewPacer(context.Background(), pacer.NewGoogleDrive()), client: server.Client()}
	f.opt.ChunkSize = 1000
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}
	_, err := rx.Upload(context.Background())
	require.NoError(t, err)
	assert.Equal(t, content, received)
}

func TestResumableUploadPartialRoundsExhausted(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 3001)
	var calls atomic.Int32
	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		n := int(calls.Add(1))
		ranges = append(ranges, r.Header.Get("Content-Range"))
		w.Header().Set("Range", "bytes=0-"+strconv.Itoa(n-1))
		w.WriteHeader(statusResumeIncomplete)
	}))
	defer server.Close()

	f := &Fs{pacer: fs.NewPacer(context.Background(), pacer.NewGoogleDrive()), client: server.Client()}
	f.opt.ChunkSize = 3000
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}

	_, err := rx.Upload(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "not fully committed")
	assert.True(t, fserrors.IsRetryError(err))
	assert.Equal(t, int32(maxPartialRounds+1), calls.Load())
	assert.NotContains(t, ranges, "bytes 3000-3000/3001", "must not start next chunk before current chunk committed")
}

func TestParseCommitted(t *testing.T) {
	assert.Equal(t, int64(1000), parseCommitted("bytes=0-999"))
	assert.Equal(t, int64(1), parseCommitted("bytes=0-0"))
	assert.Equal(t, int64(-1), parseCommitted(""))
	assert.Equal(t, int64(-1), parseCommitted("bytes=5-9"))
	assert.Equal(t, int64(-1), parseCommitted("bytes=0-x"))
}
