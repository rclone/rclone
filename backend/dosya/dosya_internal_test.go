package dosya

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const concurrentLimitBody = `{"ok":false,"error":"You have 5 uploads in progress. Wait for them to finish before starting more.","error_code":"concurrent_upload_limit","max_concurrent_uploads":5}`

func TestErrorHandlerDecodesAPIError(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Body:       io.NopCloser(strings.NewReader(concurrentLimitBody)),
	}
	err := errorHandler(resp)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "concurrent_upload_limit", apiErr.ErrorCode)
	assert.Equal(t, 5, apiErr.MaxConcurrentUploads)
	assert.Contains(t, err.Error(), "uploads in progress")
	assert.Contains(t, err.Error(), "concurrent_upload_limit")
}

func TestErrorHandlerNonJSONBody(t *testing.T) {
	// e.g. an edge (Cloudflare) response that never reached the API
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Body:       io.NopCloser(strings.NewReader("error code: 1015\n")),
	}
	err := errorHandler(resp)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	assert.Equal(t, "", apiErr.ErrorCode)
	assert.Contains(t, err.Error(), "429")
	assert.Contains(t, err.Error(), "error code: 1015")
}

func TestShouldRetryAPIErrors(t *testing.T) {
	ctx := context.Background()

	// The concurrent upload limit is handled by initUpload's slot wait,
	// not by the pacer's low level retries.
	limitErr := &api.Error{StatusCode: http.StatusBadRequest, ErrorCode: "concurrent_upload_limit"}
	retry, err := shouldRetry(ctx, &http.Response{StatusCode: http.StatusBadRequest}, limitErr)
	assert.False(t, retry)
	assert.Equal(t, limitErr, err)

	retry, _ = shouldRetry(ctx, &http.Response{StatusCode: http.StatusTooManyRequests}, &api.Error{StatusCode: http.StatusTooManyRequests})
	assert.True(t, retry)

	retry, _ = shouldRetry(ctx, &http.Response{StatusCode: http.StatusBadRequest}, &api.Error{StatusCode: http.StatusBadRequest, ErrorCode: "something_else"})
	assert.False(t, retry)
}

// swapWaitTimings shortens the slot wait timings for a test and returns a
// function which restores them
func swapWaitTimings(delay, max time.Duration) func() {
	oldDelay, oldMax := concurrentUploadRetryDelay, concurrentUploadWaitMax
	concurrentUploadRetryDelay, concurrentUploadWaitMax = delay, max
	return func() { concurrentUploadRetryDelay, concurrentUploadWaitMax = oldDelay, oldMax }
}

// newTestFs makes an Fs which talks to srv
func newTestFs(srv *httptest.Server) *Fs {
	f := newFakeFs(srv.Client().Transport)
	f.rest.SetRoot(srv.URL)
	return f
}

func TestUnlink(t *testing.T) {
	_, err := (&Fs{}).PublicLink(context.Background(), "file", 0, true)
	assert.ErrorContains(t, err, "can't remove links")
}

// The server would store these under another name, so sync would upload them
// again each time and remove what it uploaded before
func TestNamesTheServerTrims(t *testing.T) {
	ctx := context.Background()
	f := newFakeFs(rtFunc(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "GET", r.Method, "%s: only what is there may be looked for", r.URL.Path)
		if r.URL.Path != "/api/files" {
			return jsonResp(http.StatusNotFound, `{"ok":false,"error":"Not found"}`), nil
		}
		return jsonResp(http.StatusOK, `{"ok":true}`), nil
	}))
	f.dirCache.Put("dir", "fld_1")
	src := &Object{fs: f, remote: "src", file: api.FileItem{ID: "fil_1", Name: "src", SizeBytes: 1}}
	for _, name := range []string{"\u00a0name", "name\u3000", "\ufeffname", "\u2003"} {
		for what, do := range map[string]func() error{
			"Put": func() error {
				_, err := f.Put(ctx, strings.NewReader("x"), object.NewStaticObjectInfo(name, time.Now(), 1, true, nil, nil))
				return err
			},
			"Mkdir":   func() error { return f.Mkdir(ctx, name) },
			"Copy":    func() error { _, err := f.Copy(ctx, src, name); return err },
			"Move":    func() error { _, err := f.Move(ctx, src, name); return err },
			"DirMove": func() error { return f.DirMove(ctx, f, "dir", name) },
		} {
			assert.ErrorContains(t, do(), "white space", "%s of %+q", what, name)
		}
	}
	for _, test := range [][2]string{{" name ", "␠name␠"}, {"a\u00a0b", "a\u00a0b"}, {"name\u0085", "name\u0085"}} {
		got, err := f.encodeName(test[0])
		require.NoError(t, err)
		assert.Equal(t, test[1], got)
	}
}

// limitServer answers the first n init calls with the concurrent upload
// limit error and the rest with success
func limitServer(t *testing.T, n int32, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/upload/init", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) <= n {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(concurrentLimitBody))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
}

func TestInitUploadWaitsForFreeSlot(t *testing.T) {
	defer swapWaitTimings(5*time.Millisecond, 10*time.Second)()
	var calls atomic.Int32
	srv := limitServer(t, 2, &calls)
	defer srv.Close()
	f := newTestFs(srv)

	resp, err := f.initUpload(context.Background(), 10, "text/plain", target{f: f, dirID: rootID, remote: "file.txt"})
	require.NoError(t, err)
	assert.True(t, resp.OK)
	assert.Equal(t, int32(3), calls.Load())
}

func TestInitUploadGivesUpWhenSlotsStayFull(t *testing.T) {
	defer swapWaitTimings(5*time.Millisecond, 40*time.Millisecond)()
	var calls atomic.Int32
	srv := limitServer(t, 1<<30, &calls)
	defer srv.Close()
	f := newTestFs(srv)

	_, err := f.initUpload(context.Background(), 10, "text/plain", target{f: f, dirID: rootID, remote: "file.txt"})
	require.Error(t, err)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "concurrent_upload_limit", apiErr.ErrorCode)
	assert.Contains(t, err.Error(), "couldn't init upload")
	assert.GreaterOrEqual(t, calls.Load(), int32(2), "should have retried at least once")
}

func TestInitUploadStopsWaitingWhenContextCancelled(t *testing.T) {
	defer swapWaitTimings(time.Minute, time.Hour)()
	var calls atomic.Int32
	srv := limitServer(t, 1<<30, &calls)
	defer srv.Close()
	f := newTestFs(srv)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := f.initUpload(ctx, 10, "text/plain", target{f: f, dirID: rootID, remote: "file.txt"})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestMkdir(t *testing.T) {
	name := strings.Repeat("n", 90)
	deep := strings.Repeat(name+"/", 11) + name
	for _, test := range []struct {
		root, dir string
		want      int // requests to make folders
	}{
		{"", "one", 1},
		{"there", "a/b/c", 1},
		{"there/missing/root", "a/b", 2},
		{"", deep, 3}, // the server takes 500 bytes
		{"there", `it's/new`, 1},
		{"there", `it's/a "b"/c`, 2},
	} {
		t.Run(test.dir, func(t *testing.T) {
			ctx := context.Background()
			s := newFakeServer(t)
			s.mkdir("there/it's") // made by a client which doesn't replace that
			f, err := s.newFs(test.root)
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, f.Mkdir(ctx, test.dir))
				_, err = f.List(ctx, test.dir)
				require.NoError(t, err)
			}
			made := 0
			for _, route := range s.requests() {
				if route == "POST /api/folders" {
					made++
				}
			}
			assert.LessOrEqual(t, made, 2*test.want)
			s.remove(path.Join(test.root, test.dir)) // by another client
			require.NoError(t, f.Mkdir(ctx, test.dir))
			_, err = s.mustFs(test.root).List(ctx, test.dir)
			require.NoError(t, err, "is where it should be")
			folders, _ := s.inside(s.mkdir("there").ID)
			assert.LessOrEqual(t, len(folders), 2, "it's is there once")
		})
	}
}

// Files going to the same new folder don't make it more than once, and those
// for others don't wait for it
func TestMkdirAtTheSameTime(t *testing.T) {
	s := newFakeServer(t)
	f, err := s.newFs("missing")
	require.NoError(t, err)
	s.requests()
	var here atomic.Int32
	all := make(chan struct{})
	s.hook("POST /api/folders", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		s.mu.Lock()
		hasRoot := len(s.folders) > 1
		s.mu.Unlock()
		if hasRoot {
			if here.Add(1) == 4 {
				close(all)
			}
			<-all
		}
		serve(w, r)
	})
	var g errgroup.Group
	for i := range 32 {
		g.Go(func() error { return f.Mkdir(context.Background(), fmt.Sprintf("dir%d", i%4)) })
	}
	require.NoError(t, g.Wait())
	assert.Len(t, s.folders, 1+1+4)
}

func TestPurgeOfTheWorkspace(t *testing.T) {
	s := newFakeServer(t)
	f := s.mustFs("")
	assert.Error(t, f.Purge(context.Background(), ""))
	assert.Error(t, f.Rmdir(context.Background(), ""))
	assert.Empty(t, s.requests())
}

func TestServerSide(t *testing.T) {
	ctx := context.Background()
	for name, test := range map[string]struct {
		do   func(f *Fs, src fs.Object) error
		most int // requests
		want map[string]string
	}{
		"Move": {
			func(f *Fs, src fs.Object) error { _, err := f.Move(ctx, src, "to/b"); return err },
			2, map[string]string{"to/b": "source", "dir/dst": "old"},
		},
		"Copy": {
			func(f *Fs, src fs.Object) error { _, err := f.Copy(ctx, src, "to/b"); return err },
			3, map[string]string{"dir/src": "source", "to/b": "source", "dir/dst": "old"},
		},
		"CopyOver": {
			func(f *Fs, src fs.Object) error { _, err := f.Copy(ctx, src, "dir/dst"); return err },
			5, map[string]string{"dir/src": "source", "dir/dst": "source"},
		},
		"DirMove": {
			func(f *Fs, src fs.Object) error { return f.DirMove(ctx, f, "dir", "to/moved") },
			5, map[string]string{"to/moved/src": "source", "to/moved/dst": "old"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeServer(t)
			s.write("dir/src", "source")
			s.write("dir/dst", "old")
			f := s.mustFs("")
			src, err := f.NewObject(ctx, "dir/src")
			require.NoError(t, err)
			s.requests()
			require.NoError(t, test.do(f, src))
			assert.LessOrEqual(t, len(s.requests()), test.most)
			assert.Equal(t, test.want, s.contents())
		})
	}
}

// A file stays until there is a copy to replace it
func TestCopyFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newFakeServer(t)
	s.write("src", "new")
	s.write("dst", "old")
	want := s.contents()
	f := s.mustFs("")
	src, err := f.NewObject(ctx, "src")
	require.NoError(t, err)
	s.hook("POST /api/files/{id}/copy", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err = f.Copy(ctx, src, "dst")
	require.Error(t, err)
	assert.Equal(t, want, s.contents())
	s.hook("POST /api/files/{id}/copy", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		cancel()
		_, _ = io.Copy(io.Discard, r.Body) // or it isn't told that the client went away
		<-r.Context().Done()
	})
	_, err = f.Copy(ctx, src, "dst")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, want, s.contents())
}

// Something that was done isn't an error if only the answer got lost
func TestLostAnswers(t *testing.T) {
	ctx := context.Background()
	old := map[string]string{"dir/src": "source", "dir/dst": "old"}
	for name, test := range map[string]struct {
		route string
		do    func(f *Fs, src fs.Object) error
		want  map[string]string
	}{
		"Copy": {
			"POST /api/files/{id}/copy",
			func(f *Fs, src fs.Object) error { _, err := f.Copy(ctx, src, "new"); return err },
			map[string]string{"dir/src": "source", "dir/dst": "old", "new": "source"},
		},
		"CopyOver": {
			"POST /api/files/{id}/copy",
			func(f *Fs, src fs.Object) error { _, err := f.Copy(ctx, src, "dir/dst"); return err },
			map[string]string{"dir/src": "source", "dir/dst": "source"},
		},
		"Move": {
			"PUT /api/files/{id}/move",
			func(f *Fs, src fs.Object) error { _, err := f.Move(ctx, src, "new"); return err },
			map[string]string{"new": "source", "dir/dst": "old"},
		},
		"DirMove": {
			"PUT /api/folders/{id}/move",
			func(f *Fs, src fs.Object) error { return f.DirMove(ctx, f, "dir", "empty/other") },
			map[string]string{"empty/other/src": "source", "empty/other/dst": "old"},
		},
		"Remove": {
			"DELETE /api/files/{id}",
			func(f *Fs, src fs.Object) error { return src.Remove(ctx) },
			map[string]string{"dir/dst": "old"},
		},
		"Purge": {
			"DELETE /api/folders/{id}",
			func(f *Fs, src fs.Object) error { return f.Purge(ctx, "dir") },
			map[string]string{},
		},
		"Rmdir": {
			"DELETE /api/folders/{id}",
			func(f *Fs, src fs.Object) error { return f.Rmdir(ctx, "empty") },
			old,
		},
		"Put": {
			"PUT /api/upload/file",
			func(f *Fs, src fs.Object) error {
				_, err := f.Put(ctx, strings.NewReader("x"), upload("new", "x"))
				return err
			},
			map[string]string{"dir/src": "source", "dir/dst": "old", "new": "x"},
		},
		"PutInParts": {
			"POST /api/upload/{id}/complete",
			func(f *Fs, src fs.Object) error {
				f.opt.UploadCutoff = 0
				_, err := f.Put(ctx, strings.NewReader("content"), upload("new", "content"))
				return err
			},
			map[string]string{"dir/src": "source", "dir/dst": "old", "new": "content"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeServer(t)
			for remote, content := range old {
				s.write(remote, content)
			}
			s.mkdir("empty")
			f := s.mustFs("")
			src, err := f.NewObject(ctx, "dir/src")
			require.NoError(t, err)
			s.hookOnce(test.route, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
				serve(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			})
			assert.NoError(t, test.do(f, src))
			assert.Equal(t, test.want, s.contents())
		})
	}
}

// but another file that got there first isn't taken for the copy
func TestCopyTaken(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	s.write("src", "source")
	f := s.mustFs("")
	src, err := f.NewObject(ctx, "src")
	require.NoError(t, err)
	s.hookOnce("POST /api/files/{id}/copy", func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		s.write("dst", "another")
		serve(w, r)
	})
	_, err = f.Copy(ctx, src, "dst")
	assert.ErrorContains(t, err, "taken")
}
