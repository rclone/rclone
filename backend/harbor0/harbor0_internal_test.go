package harbor0

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/harbor0/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
)

func TestIsJunk(t *testing.T) {
	for name, want := range map[string]bool{
		"._Screen Recording.mov": true,
		"._.DS_Store":            true,
		".DS_Store":              true,
		"Thumbs.db":              true,
		"desktop.ini":            true,
		"~$Report.docx":          true,
		"Screen Recording.mov":   false,
		".env":                   false,
		"a._b":                   false,
		"Desktop.ini.bak":        false,
	} {
		if got := isJunk(name); got != want {
			t.Errorf("isJunk(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	withHeader := func(value string) *http.Response {
		return &http.Response{Header: http.Header{"Retry-After": {value}}}
	}
	for _, test := range []struct {
		resp *http.Response
		want time.Duration
	}{
		{withHeader("42"), 42 * time.Second},
		{withHeader("1"), time.Second},
		{withHeader("0"), rateLimitSleep},
		{withHeader("soon"), rateLimitSleep},
		{&http.Response{Header: http.Header{}}, rateLimitSleep},
		{nil, rateLimitSleep},
	} {
		if got := retryAfter(test.resp); got != test.want {
			t.Errorf("retryAfter(%v) = %v, want %v", test.resp, got, test.want)
		}
	}
}

func TestShouldRetryConcurrentUpdate(t *testing.T) {
	err := &api.Error{StatusCode: http.StatusConflict}
	err.Body.Code = api.CodeConcurrent
	if retry, _ := shouldRetry(context.Background(), &http.Response{StatusCode: http.StatusConflict}, err); !retry {
		t.Error("CONCURRENT_UPDATE should be retried")
	}
	err.Body.Code = api.CodeNameConflict
	if retry, _ := shouldRetry(context.Background(), &http.Response{StatusCode: http.StatusConflict}, err); retry {
		t.Error("NAME_CONFLICT should not be retried")
	}
}

// TestLookupInvalidOtherForm checks that a name whose other form the server
// rejects as invalid (a plain name over its length limit) is simply not found.
func TestLookupInvalidOtherForm(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		asked = append(asked, name)
		w.Header().Set("Content-Type", "application/json")
		if isEncryptedName(name) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"ITEM_NOT_FOUND","message":"Item was not found."}}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"VALIDATION_ERROR","message":"Check the request fields."}}`))
	}))
	defer srv.Close()
	ctx := context.Background()
	f := &Fs{
		opt:        Options{Enc: encoder.Display},
		srv:        rest.NewClient(srv.Client()).SetRoot(srv.URL),
		pacer:      fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond))),
		encrypted:  true,
		sealNew:    true,
		mixedNames: true,
		keys:       newAccountKeys(make([]byte, 32)),
	}
	f.srv.SetErrorHandler(errorHandler)
	item, err := f.lookup(ctx, "root", string(make([]byte, 250)))
	if err != nil || item != nil {
		t.Fatalf("lookup = %v, %v; want not found", item, err)
	}
	if len(asked) != 2 {
		t.Fatalf("asked for %d names, want the encrypted and the plain form", len(asked))
	}

	// The same error for the encrypted form, which should be valid, is still an error.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"VALIDATION_ERROR","message":"Check the request fields."}}`))
	})
	var apiErr *api.Error
	if _, err := f.lookup(ctx, "root", "short.txt"); !errors.As(err, &apiErr) || apiErr.Body.Code != api.CodeValidation {
		t.Fatalf("lookup error = %v, want VALIDATION_ERROR", err)
	}
}
