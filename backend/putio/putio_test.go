// Test Put.io filesystem interface
package putio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/putdotio/go-putio/putio"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/pacer"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestPutio:",
		NilObject:  (*Object)(nil),
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingReadCloser struct {
	io.Reader
	closed atomic.Int32
}

func newTrackingBody(s string) *trackingReadCloser {
	return &trackingReadCloser{Reader: strings.NewReader(s)}
}

func (b *trackingReadCloser) Close() error {
	b.closed.Add(1)
	return nil
}

func newTestFs(t *testing.T, oAuthRT, httpRT http.RoundTripper) *Fs {
	t.Helper()
	ctx := context.Background()
	oAuthClient := &http.Client{Transport: oAuthRT}
	httpClient := &http.Client{Transport: httpRT}
	return &Fs{
		name:        "TestPutio",
		pacer:       fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(5*time.Millisecond), pacer.DecayConstant(1))),
		client:      putio.NewClient(oAuthClient),
		httpClient:  httpClient,
		oAuthClient: oAuthClient,
	}
}

func TestCreateUploadClosesBody(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()

	t.Run("success", func(t *testing.T) {
		body := newTrackingBody("")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("location", "https://upload.put.io/files/abc")
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     h,
				Body:       body,
				Request:    req,
			}, nil
		}), nil)

		loc, err := f.createUpload(ctx, "file.txt", 10, "0", now, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if loc != "https://upload.put.io/files/abc" {
			t.Fatalf("unexpected location: %q", loc)
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("expected response body closed once, got %d", got)
		}
	})

	t.Run("non-201", func(t *testing.T) {
		body := newTrackingBody("bad request")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		}), nil)

		_, err := f.createUpload(ctx, "file.txt", 10, "0", now, nil)
		if err == nil {
			t.Fatal("expected error for non-201 response")
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("expected response body closed once, got %d", got)
		}
	})

	t.Run("empty-location", func(t *testing.T) {
		body := newTrackingBody("")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		}), nil)

		_, err := f.createUpload(ctx, "file.txt", 10, "0", now, nil)
		if err == nil {
			t.Fatal("expected error for empty location header")
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("expected response body closed once, got %d", got)
		}
	})

	t.Run("error-with-non-nil-resp", func(t *testing.T) {
		body := newTrackingBody("redirect failed")
		sentinel := errors.New("redirect error")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Location", "https://upload.put.io/other")
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     h,
				Body:       body,
				Request:    req,
			}, nil
		}), nil)
		f.oAuthClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return sentinel
		}

		_, err := f.createUpload(ctx, "file.txt", 10, "0", now, nil)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
		if got := body.closed.Load(); got < 1 {
			t.Fatalf("expected response body closed, got %d", got)
		}
	})
}

func TestGetServerOffsetClosesBody(t *testing.T) {
	ctx := context.Background()

	t.Run("success", func(t *testing.T) {
		body := newTrackingBody("")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("upload-offset", "42")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       body,
				Request:    req,
			}, nil
		}), nil)

		offset, err := f.getServerOffset(ctx, "https://upload.put.io/files/abc")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if offset != 42 {
			t.Fatalf("expected offset 42, got %d", offset)
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("expected response body closed once, got %d", got)
		}
	})

	t.Run("non-200", func(t *testing.T) {
		body := newTrackingBody("not found")
		f := newTestFs(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		}), nil)

		_, err := f.getServerOffset(ctx, "https://upload.put.io/files/abc")
		if err == nil {
			t.Fatal("expected error for non-200 response")
		}
		if got := body.closed.Load(); got != 1 {
			t.Fatalf("expected response body closed once, got %d", got)
		}
	})
}

func TestObjectOpenClosesBody(t *testing.T) {
	ctx := context.Background()

	urlRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"url":"https://download.put.io/file/123"}`)),
			Request:    req,
		}, nil
	})

	t.Run("5xx-retry-then-200", func(t *testing.T) {
		failedBody := newTrackingBody("temporary error")
		okBody := newTrackingBody("hello putio")
		var attempts atomic.Int32

		f := newTestFs(t, urlRT, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     make(http.Header),
					Body:       failedBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       okBody,
				Request:    req,
			}, nil
		}))

		o := &Object{fs: f, file: &putio.File{ID: 123}, remote: "test.txt"}
		rc, err := o.Open(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected 2 attempts, got %d", got)
		}
		if got := failedBody.closed.Load(); got != 1 {
			t.Fatalf("expected failed attempt body closed once, got %d", got)
		}
		if got := okBody.closed.Load(); got != 0 {
			t.Fatalf("expected success body still open before caller closes, got %d", got)
		}
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("unexpected read error: %v", err)
		}
		if string(data) != "hello putio" {
			t.Fatalf("unexpected body content: %q", string(data))
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("unexpected close error: %v", err)
		}
		if got := okBody.closed.Load(); got != 1 {
			t.Fatalf("expected success body closed once after caller closes, got %d", got)
		}
	})

	t.Run("4xx-error", func(t *testing.T) {
		errBody := newTrackingBody("forbidden")
		f := newTestFs(t, urlRT, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       errBody,
				Request:    req,
			}, nil
		}))

		o := &Object{fs: f, file: &putio.File{ID: 123}, remote: "test.txt"}
		rc, err := o.Open(ctx)
		if rc != nil {
			t.Fatalf("expected nil ReadCloser on error, got %v", rc)
		}
		if err == nil {
			t.Fatal("expected error for 4xx response")
		}
		if !fserrors.IsNoRetryError(err) {
			t.Errorf("expected non-retryable error, got %T: %v", err, err)
		}
		if got := errBody.closed.Load(); got != 1 {
			t.Errorf("expected 4xx response body closed once, got %d", got)
		}
	})
}
