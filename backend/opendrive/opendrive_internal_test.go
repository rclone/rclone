package opendrive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SetUploadChunkSize changes the configured chunk size, returning the old value.
//
// It is only called by the integration tests while no transfer is in progress.
func (f *Fs) SetUploadChunkSize(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	var old fs.SizeSuffix
	old, f.opt.ChunkSize = f.opt.ChunkSize, cs
	return old, nil
}

var _ fstests.SetUploadChunkSizer = (*Fs)(nil)

// newTestFs returns an Fs which talks to a fake server where each path prefix
// is answered by the matching handler. A login handler is supplied if needed.
func newTestFs(t *testing.T, root string, handlers map[string]http.HandlerFunc) *Fs {
	if handlers["/session/login.json"] == nil {
		handlers["/session/login.json"] = func(w http.ResponseWriter, r *http.Request) {
			reply(t, w, http.StatusOK, map[string]any{"SessionID": "session1"})
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for prefix, handler := range handlers {
			if strings.HasPrefix(r.URL.Path, prefix) {
				handler(w, r)
				return
			}
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	t.Cleanup(ts.Close)
	oldEndpoint := endpoint
	endpoint = ts.URL
	t.Cleanup(func() { endpoint = oldEndpoint })
	f, err := NewFs(context.Background(), "test", root, configmap.Simple{
		"username":   "user",
		"password":   obscure.MustObscure("password"),
		"chunk_size": "1Mi",
		"access":     "private",
	})
	require.NoError(t, err)
	return f.(*Fs)
}

// reply writes v as JSON with the status code given
func reply(t *testing.T, w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	assert.NoError(t, json.NewEncoder(w).Encode(v))
}

func TestRmdirNotEmpty(t *testing.T) {
	f := newTestFs(t, "", map[string]http.HandlerFunc{
		"/folder/list.json/session1/0": func(w http.ResponseWriter, r *http.Request) {
			reply(t, w, http.StatusOK, map[string]any{"Folders": []any{map[string]any{"FolderID": "1", "Name": "dir"}}})
		},
		"/folder/list.json/session1/1": func(w http.ResponseWriter, r *http.Request) {
			reply(t, w, http.StatusOK, map[string]any{"Folders": []any{map[string]any{"FolderID": "2", "Name": "subdir"}}})
		},
		"/folder/remove.json": func(w http.ResponseWriter, r *http.Request) {
			t.Error("removed a directory which has a subdirectory")
		},
	})
	assert.ErrorIs(t, f.Rmdir(context.Background(), "dir"), fs.ErrorDirectoryNotEmpty)
}
