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

// TestResumableUploadPartialCommitMultiChunk checks that a partly committed
// chunk is completed before uploading advances to the next chunk.
func TestResumableUploadPartialCommitMultiChunk(t *testing.T) {
	content := bytes.Repeat([]byte("abcdefghij"), 250) // 2500 bytes, chunks of 1000
	var received []byte
	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		ranges = append(ranges, r.Header.Get("Content-Range"))

		switch len(ranges) {
		case 1:
			require.Len(t, body, 1000)
			received = append(received, body[:500]...) // commit only the first half
			w.Header().Set("Range", "bytes=0-499")
			w.WriteHeader(statusResumeIncomplete)
		case 2:
			received = append(received, body...) // complete the first chunk
			w.Header().Set("Range", "bytes=0-999")
			w.WriteHeader(statusResumeIncomplete)
		case 3:
			received = append(received, body...) // second chunk
			w.Header().Set("Range", "bytes=0-1999")
			w.WriteHeader(statusResumeIncomplete)
		case 4:
			received = append(received, body...) // third chunk
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"fake-id"}`))
		default:
			t.Errorf("unexpected request %d", len(ranges))
		}
	}))
	defer server.Close()

	f := &Fs{pacer: fs.NewPacer(context.Background(), pacer.NewGoogleDrive()), client: server.Client()}
	f.opt.ChunkSize = 1000
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}

	_, err := rx.Upload(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"bytes 0-999/2500",
		"bytes 500-999/2500",
		"bytes 1000-1999/2500",
		"bytes 2000-2499/2500",
	}, ranges)
	assert.Equal(t, content, received, "server should end up with the whole file exactly once")
}

// TestResumableUploadMissingRange checks that a 308 without a Range header
// retains the existing assumption that the chunk was fully received.
func TestResumableUploadMissingRange(t *testing.T) {
	content := bytes.Repeat([]byte("abcdefghij"), 200) // 2000 bytes, chunks of 1000
	var received []byte
	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		ranges = append(ranges, r.Header.Get("Content-Range"))

		received = append(received, body...)
		if len(ranges) == 1 {
			w.WriteHeader(statusResumeIncomplete) // deliberately no Range header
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
	require.Len(t, ranges, 2, "missing Range must not cause the chunk to be resent")
	assert.Equal(t, "bytes 0-999/2000", ranges[0])
	assert.Equal(t, "bytes 1000-1999/2000", ranges[1], "upload should advance by a full chunk")
	assert.Equal(t, content, received)
}

// TestResumableUploadMalformedRange checks that a 308 with a present but
// unparseable Range header fails instead of advancing as if the whole
// chunk had been committed (unlike a missing Range header).
func TestResumableUploadMalformedRange(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 1000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		w.Header().Set("Range", "bytes=0-abc") // garbled committed range
		w.WriteHeader(statusResumeIncomplete)
	}))
	defer server.Close()

	f := &Fs{pacer: fs.NewPacer(context.Background(), pacer.NewGoogleDrive()), client: server.Client()}
	f.opt.ChunkSize = 1000
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}

	_, err := rx.Upload(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "unparseable Range header")
}

// TestResumableUploadOverCommitted checks that a Range claiming more bytes
// than were sent for the chunk is rejected rather than silently accepted.
func TestResumableUploadOverCommitted(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 1000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		w.Header().Set("Range", "bytes=0-1000") // one byte beyond chunk and ContentLength
		w.WriteHeader(statusResumeIncomplete)
	}))
	defer server.Close()

	f := &Fs{pacer: fs.NewPacer(context.Background(), pacer.NewGoogleDrive()), client: server.Client()}
	f.opt.ChunkSize = 1000
	rx := &resumableUpload{f: f, remote: "remote", URI: server.URL, Media: bytes.NewReader(content),
		MediaType: "application/octet-stream", ContentLength: int64(len(content))}

	_, err := rx.Upload(context.Background())
	require.Error(t, err)
	assert.ErrorContains(t, err, "server committed 1001 bytes, beyond chunk end 1000")
	assert.Equal(t, int32(1), calls.Load())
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
	for header, want := range map[string]int64{
		"bytes=0-999": 1000,
		"bytes=0-0":   1,
		// A missing header keeps the assume-fully-committed behaviour.
		"": -1,
	} {
		got, err := parseCommitted(header)
		require.NoError(t, err, "header %q", header)
		assert.Equal(t, want, got, "header %q", header)
	}

	// Present but unparseable headers must error, not silently read as
	// "missing" — including a non-zero start, trailing junk, a negative
	// or unparseable end, and MaxInt64 (whose +1 would wrap negative).
	for _, header := range []string{
		"bytes=5-9",
		"bytes=0-x",
		"bytes=0-999junk",
		"bytes=0--1",
		"bytes=0-9223372036854775807",
		"nonsense",
	} {
		_, err := parseCommitted(header)
		assert.Error(t, err, "header %q", header)
	}
}
