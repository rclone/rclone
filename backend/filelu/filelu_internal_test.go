package filelu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckRootFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/folder/list":
			folderPath := r.URL.Query().Get("folder_path")
			var resp map[string]any
			if folderPath == "/" || folderPath == "" {
				resp = map[string]any{
					"status": 200,
					"msg":    "OK",
					"result": map[string]any{
						"folders": []map[string]any{{"name": "photos", "path": "/photos"}},
						"files":   []map[string]any{{"name": "VIP-City.jpeg", "file_code": "abc123def456", "size": 42}},
					},
				}
			} else if folderPath == "/photos" {
				resp = map[string]any{
					"status": 200,
					"msg":    "OK",
					"result": map[string]any{
						"folders": []map[string]any{},
						"files":   []map[string]any{{"name": "pic.jpg", "file_code": "xyz789uvw012", "size": 10}},
					},
				}
			} else {
				resp = map[string]any{"status": 404, "msg": "not found"}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/file/info2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200,
				"msg":    "OK",
				"result": []map[string]any{{"file_code": r.URL.Query().Get("file_code"), "size": "42"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	newTestFs := func(root string) *Fs {
		return &Fs{
			name:   "FileLu",
			root:   root,
			opt:    Options{Key: "test-key"},
			srv:    rest.NewClient(srv.Client()).SetRoot(srv.URL),
			client: srv.Client(),
			pacer:  pacer.New(),
		}
	}

	for _, tc := range []struct {
		name     string
		root     string
		wantRoot string
		wantErr  error
	}{
		{name: "file in root", root: "VIP-City.jpeg", wantRoot: "", wantErr: fs.ErrorIsFile},
		{name: "folder in root", root: "photos", wantRoot: "photos", wantErr: nil},
		{name: "missing in root", root: "missing", wantRoot: "missing", wantErr: nil},
		{name: "file in subdirectory", root: "photos/pic.jpg", wantRoot: "photos", wantErr: fs.ErrorIsFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestFs(tc.root)
			rootContainer, _ := rootSplit(f.root)
			require.NotEmpty(t, rootContainer)
			err := f.checkRootFile(context.Background())
			assert.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.wantRoot, f.Root())
		})
	}
}

// SetUploadChunkSize changes the configured chunk size, returning the old value.
//
// It is only called by the integration tests while no transfer is in progress.
func (f *Fs) SetUploadChunkSize(cs fs.SizeSuffix) (fs.SizeSuffix, error) {
	var old fs.SizeSuffix
	old, f.opt.ChunkSize = f.opt.ChunkSize, cs
	return old, nil
}

// SetUploadCutoff changes the configured upload cutoff, returning the old value.
//
// It is only called by the integration tests while no transfer is in progress.
func (f *Fs) SetUploadCutoff(cutoff fs.SizeSuffix) (fs.SizeSuffix, error) {
	var old fs.SizeSuffix
	old, f.opt.UploadCutoff = f.opt.UploadCutoff, cutoff
	return old, nil
}

var (
	_ fstests.SetUploadChunkSizer = (*Fs)(nil)
	_ fstests.SetUploadCutoffer   = (*Fs)(nil)
)
