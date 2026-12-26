//go:build !windows && !darwin

package webdav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed request body must not turn an incomplete replacement into a commit.
func TestPutRejectsIncompleteBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int64
		body func() io.Reader
	}{
		{"short", 8, func() io.Reader { return strings.NewReader("part") }},
		{"long", 2, func() io.Reader { return strings.NewReader("part") }},
		{"unknown_length_error", -1, func() io.Reader { return io.MultiReader(strings.NewReader("part"), failedDAVBody{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(root+"/target", []byte("original"), 0600))
			f, err := fs.NewFs(context.Background(), root)
			require.NoError(t, err)
			opt := Opt
			opt.HTTP.ListenAddr = []string{testBindAddress}
			w, err := newWebDAV(context.Background(), f, &opt, &vfscommon.Opt, &proxy.Opt)
			require.NoError(t, err)
			defer func() { assert.NoError(t, w.Shutdown()) }()
			for _, name := range []string{"target", "missing"} {
				req := httptest.NewRequest("PUT", "http://fixture/"+name, tc.body())
				req.ContentLength = tc.size
				out := httptest.NewRecorder()
				w.ServeHTTP(out, req)
				require.GreaterOrEqual(t, out.Code, 400)
				b, err := os.ReadFile(root + "/target")
				require.NoError(t, err)
				require.Equal(t, "original", string(b))
				_, err = os.Stat(root + "/missing")
				require.True(t, os.IsNotExist(err))
			}
		})
	}
}

type failedDAVBody struct{}

func (failedDAVBody) Read([]byte) (int, error) { return 0, errors.New("injected request body failure") }

func TestPutAcceptsCompleteBody(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		size       int64
	}{{"empty", "", 0}, {"known", "complete", 8}, {"unknown", "complete", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(root+"/target", []byte("original"), 0600))
			f, err := fs.NewFs(context.Background(), root)
			require.NoError(t, err)
			opt := Opt
			opt.HTTP.ListenAddr = []string{testBindAddress}
			w, err := newWebDAV(context.Background(), f, &opt, &vfscommon.Opt, &proxy.Opt)
			require.NoError(t, err)
			defer func() { assert.NoError(t, w.Shutdown()) }()
			req := httptest.NewRequest("PUT", "http://fixture/target", strings.NewReader(tc.body))
			req.ContentLength = tc.size
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			require.Equal(t, 201, out.Code)
			b, err := os.ReadFile(root + "/target")
			require.NoError(t, err)
			require.Equal(t, tc.body, string(b))
		})
	}
}

func TestCopySourceFailureRejectsPartialFile(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprint(short), func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(root+"/source", []byte("replacement"), 0600))
			require.NoError(t, os.WriteFile(root+"/target", []byte("original"), 0600))
			f, err := fs.NewFs(context.Background(), root)
			require.NoError(t, err)
			wrapped := &copyFaultFs{Fs: f, short: short}
			opt := Opt
			opt.HTTP.ListenAddr = []string{testBindAddress}
			opt.HTTP.BaseURL = "/prefix"
			w, err := newWebDAV(context.Background(), wrapped, &opt, &vfscommon.Opt, &proxy.Opt)
			require.NoError(t, err)
			defer func() { assert.NoError(t, w.Shutdown()) }()
			for _, target := range []string{"target", "missing"} {
				req := httptest.NewRequest("COPY", "http://fixture/source", nil)
				req.Header.Set("Destination", "http://fixture/prefix/"+target)
				out := httptest.NewRecorder()
				w.ServeHTTP(out, req)
				require.Positive(t, wrapped.opens.Load())
				require.GreaterOrEqual(t, out.Code, 400)
				_, err := os.Stat(root + "/" + target)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

type copyFaultFs struct {
	fs.Fs
	short bool
	opens atomic.Int32
}

func (f *copyFaultFs) wrap(o fs.Object) fs.Object {
	if o.Remote() == "source" {
		return &copyFaultObject{Object: o, short: f.short, owner: f}
	}
	return o
}
func (f *copyFaultFs) NewObject(ctx context.Context, name string) (fs.Object, error) {
	o, e := f.Fs.NewObject(ctx, name)
	if e != nil {
		return nil, e
	}
	return f.wrap(o), nil
}
func (f *copyFaultFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	entries, e := f.Fs.List(ctx, dir)
	for i, x := range entries {
		if o, ok := x.(fs.Object); ok {
			entries[i] = f.wrap(o)
		}
	}
	return entries, e
}

type copyFaultObject struct {
	fs.Object
	short bool
	owner *copyFaultFs
}

func (o *copyFaultObject) Open(context.Context, ...fs.OpenOption) (io.ReadCloser, error) {
	o.owner.opens.Add(1)
	if o.short {
		return io.NopCloser(strings.NewReader("part")), nil
	}
	return io.NopCloser(io.MultiReader(strings.NewReader("part"), failedDAVBody{})), nil
}
