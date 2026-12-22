//go:build !plan9 && !solaris

package iclouddrive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/iclouddrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseNormalizedID checks the drivewsid/etag split.
func TestParseNormalizedID(t *testing.T) {
	f := &Fs{}
	for _, tc := range []struct {
		rid, wantID, wantEtag string
	}{
		{"FOLDER::z::doc#etag", "FOLDER::z::doc", "etag"},
		{"FOLDER::z::doc", "FOLDER::z::doc", ""},
	} {
		t.Run(tc.rid, func(t *testing.T) {
			id, etag := f.parseNormalizedID(tc.rid)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantEtag, etag)
		})
	}
}

// TestIDJoin checks joining and the replace-existing-etag behaviour.
func TestIDJoin(t *testing.T) {
	f := &Fs{}
	assert.Equal(t, "FOLDER::z::doc#etag", f.IDJoin("FOLDER::z::doc", "etag"))
	// An ID that already carries an etag has it replaced, not appended.
	assert.Equal(t, "FOLDER::z::doc#new", f.IDJoin("FOLDER::z::doc#old", "new"))
}

// TestSharedUploadTempName verifies that temporary upload names keep the extension
// for content type handling.
func TestSharedUploadTempName(t *testing.T) {
	assert.Equal(t, ".rclone-upload-token.txt", sharedUploadTempName("report.txt", "token"))
	assert.Equal(t, ".rclone-upload-token.gz", sharedUploadTempName("archive.tar.gz", "token"))
	assert.Equal(t, ".rclone-upload-token", sharedUploadTempName("noext", "token"))
	assert.Equal(t, ".rclone-upload-token", sharedUploadTempName("trailingdot.", "token"))
	assert.Equal(t, ".rclone-upload-token", sharedUploadTempName(".hidden", "token"))
}

const (
	testRootID  = "FOLDER::com.apple.CloudDocs::root"
	testShareID = `"share":"TO_ME","shareID":{"shareName":"s","recordName":"share-record","zoneID":{"zoneName":"zone","ownerRecordName":"owner"}}`
)

// fakeShare is an iCloud with the folder "Share" shared by another Apple ID, which
// has the empty folder "empty" and the folder "sub" with the file "old.txt" in it.
type fakeShare struct {
	t        *testing.T
	calls    []string          // requests which change something, in order
	failures map[string]string // CloudKit error to return for a call
}

func (s *fakeShare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	assert.NoError(s.t, err)
	reply := func(text string) { _, _ = io.WriteString(w, text) }
	folder := func(kind, id, name string) string {
		return `{"type":"FOLDER","drivewsid":"` + kind + `::zone::` + id + `","name":"` + name + `","etag":"e",` + testShareID + `}`
	}
	switch r.URL.Path {
	case "/retrieveItemDetailsInFolders":
		var req []struct {
			ID    string       `json:"drivewsid"`
			Share *api.ShareID `json:"shareID"`
		}
		if !assert.NoError(s.t, json.Unmarshal(body, &req)) || !assert.Len(s.t, req, 1) {
			return
		}
		assert.Equal(s.t, strings.HasPrefix(req[0].ID, "FOLDER_IN_SHARED_FOLDER::"), req[0].Share != nil)
		items := ""
		switch req[0].ID {
		case testRootID:
			items = folder("SHARED_FOLDER", "alias", "Share")
		case "SHARED_FOLDER::zone::alias":
			items = folder("FOLDER_IN_SHARED_FOLDER", "sub", "sub") + "," + folder("FOLDER_IN_SHARED_FOLDER", "empty", "empty")
		case "FOLDER_IN_SHARED_FOLDER::zone::sub":
			items = `{"type":"FILE","drivewsid":"FILE_IN_SHARED_FOLDER::zone::old","docwsid":"old","name":"old","extension":"txt","size":3,"etag":"e",` + testShareID + `}`
		}
		reply(`[{"status":"OK","items":[` + items + `]}]`)
	case "/ws/zone/upload/web/owner/share-record":
		reply(`[{"document_id":"new","url":"http://` + r.Host + `/content"}]`)
	case "/content":
		reply(`{"singleFile":{"size":3}}`)
	case "/ws/zone/update/shared/owner":
		var req api.UpdateFileInfo
		assert.NoError(s.t, json.Unmarshal(body, &req))
		name := req.Path.Path
		if strings.HasPrefix(name, ".rclone-upload-") {
			name = "TEMP" + path.Ext(name)
		}
		s.calls = append(s.calls, "upload "+req.Path.StartingDocumentID+"/"+name)
		reply(`{"results":[{"document":{"document_id":"new","type":"FILE"}}]}`)
	case "/database/1/com.apple.clouddocs/production/shared/records/lookup":
		var req struct {
			Records []struct {
				RecordName string `json:"recordName"`
			} `json:"records"`
		}
		assert.NoError(s.t, json.Unmarshal(body, &req))
		var records []string
		for _, record := range req.Records {
			records = append(records, `{"recordName":"`+record.RecordName+`","recordChangeTag":"t"}`)
		}
		reply(`{"records":[` + strings.Join(records, ",") + `]}`)
	case "/database/1/com.apple.clouddocs/production/shared/records/modify":
		var req struct {
			ZoneID     api.CKZoneID `json:"zoneID"`
			Operations []struct {
				OperationType string `json:"operationType"`
				Record        struct {
					RecordName string `json:"recordName"`
					Parent     struct {
						RecordName string `json:"recordName"`
					} `json:"parent"`
				} `json:"record"`
			} `json:"operations"`
		}
		assert.NoError(s.t, json.Unmarshal(body, &req))
		assert.Equal(s.t, api.CKZoneID{ZoneName: "zone", OwnerRecordName: "owner"}, req.ZoneID)
		op := req.Operations[len(req.Operations)-1]
		call := strings.TrimSpace(op.OperationType + " " + op.Record.RecordName + " " + op.Record.Parent.RecordName)
		s.calls = append(s.calls, call)
		if code := s.failures[call]; code != "" {
			reply(`{"records":[{"recordName":"` + op.Record.RecordName + `","serverErrorCode":"` + code + `"}]}`)
			return
		}
		reply(`{"records":[]}`)
	case "/moveItems", "/renameItems":
		var req struct {
			Items []struct {
				ID string `json:"drivewsid"`
			} `json:"items"`
		}
		if !assert.NoError(s.t, json.Unmarshal(body, &req)) || !assert.Len(s.t, req.Items, 1) {
			return
		}
		s.calls = append(s.calls, strings.TrimPrefix(r.URL.Path, "/")+" "+req.Items[0].ID)
		reply(`{"items":[{"status":"OK","drivewsid":"` + req.Items[0].ID + `","etag":"e"}]}`)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// newSharedFs returns an Fs talking to a fakeShare
func newSharedFs(t *testing.T) (*Fs, *fakeShare) {
	t.Helper()
	fake := &fakeShare{t: t, failures: map[string]string{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	client, err := api.New("", "", "", "", nil, nil, "test", "")
	require.NoError(t, err)
	webservices := map[string]map[string]string{}
	for _, name := range []string{api.WsDrive, api.WsDocs, api.WsPhotos} {
		webservices[name] = map[string]string{"url": server.URL, "status": "active"}
	}
	raw, err := json.Marshal(map[string]any{"webservices": webservices})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &client.Session.AccountInfo))

	f := &Fs{
		name:   "test",
		icloud: client,
		rootID: testRootID,
		pacer:  fs.NewPacer(context.Background(), pacer.NewDefault(pacer.MinSleep(time.Microsecond))),
	}
	f.service, err = client.DriveService()
	require.NoError(t, err)
	f.dirCache = dircache.New("", testRootID, f)
	return f, fake
}

func putShared(t *testing.T, f *Fs, remote string) (fs.Object, error) {
	t.Helper()
	src := object.NewStaticObjectInfo(remote, time.Unix(1700000000, 0), 3, true, nil, nil)
	return f.Put(t.Context(), strings.NewReader("new"), src)
}

func TestSharedPutNew(t *testing.T) {
	f, fake := newSharedFs(t)
	o, err := putShared(t, f, "Share/sub/new.txt")
	require.NoError(t, err)
	assert.Equal(t, []string{"upload sub/new.txt"}, fake.calls)
	assert.NotNil(t, o.(*Object).share)

	// The shared folder itself has a different ID for its owner
	fake.calls = nil
	_, err = putShared(t, f, "Share/new.txt")
	require.NoError(t, err)
	assert.Equal(t, []string{"upload share-record/new.txt"}, fake.calls)
}

// The old version must stay until the new one is there, and must be gone before the
// new one gets its name.
func TestSharedOverwrite(t *testing.T) {
	const (
		upload    = "upload sub/TEMP.txt"
		deleteOld = "delete documentStructure/OLD"
		deleteNew = "delete documentStructure/NEW"
		rename    = "update documentStructure/NEW directory/SUB"
	)
	t.Run("ok", func(t *testing.T) {
		f, fake := newSharedFs(t)
		o, err := putShared(t, f, "Share/sub/old.txt")
		require.NoError(t, err)
		assert.Equal(t, []string{upload, deleteOld, rename}, fake.calls)
		assert.Equal(t, "FILE_IN_SHARED_FOLDER::zone::new", o.(*Object).driveID)
	})
	t.Run("delete fails", func(t *testing.T) {
		f, fake := newSharedFs(t)
		fake.failures[deleteOld] = "ACCESS_DENIED"
		_, err := putShared(t, f, "Share/sub/old.txt")
		require.ErrorContains(t, err, "ACCESS_DENIED")
		assert.Equal(t, []string{upload, deleteOld, deleteNew}, fake.calls)
	})
	t.Run("rename fails", func(t *testing.T) {
		f, fake := newSharedFs(t)
		fake.failures[rename] = "CONFLICT"
		_, err := putShared(t, f, "Share/sub/old.txt")
		require.ErrorContains(t, err, ".rclone-upload-")
		assert.Equal(t, []string{upload, deleteOld, rename}, fake.calls)
	})
}

func TestSharedRemove(t *testing.T) {
	f, fake := newSharedFs(t)
	o, err := f.NewObject(t.Context(), "Share/sub/old.txt")
	require.NoError(t, err)
	require.NoError(t, o.Remove(t.Context()))
	assert.Equal(t, []string{"delete documentStructure/OLD"}, fake.calls)
}

func TestSharedRmdir(t *testing.T) {
	f, fake := newSharedFs(t)
	require.ErrorIs(t, f.Rmdir(t.Context(), "Share/sub"), fs.ErrorDirectoryNotEmpty)
	require.ErrorIs(t, f.Purge(t.Context(), "Share/empty"), fs.ErrorCantPurge)
	assert.Empty(t, fake.calls)
	require.NoError(t, f.Rmdir(t.Context(), "Share/empty"))
	assert.Equal(t, []string{"delete directory/EMPTY"}, fake.calls)
}

func TestSharedMove(t *testing.T) {
	f, fake := newSharedFs(t)
	ctx := t.Context()

	require.NoError(t, f.DirMove(ctx, f, "Share/empty", "Share/sub/moved"))
	require.NoError(t, f.DirMove(ctx, f, "Share/empty", "Share/renamed"))
	assert.Equal(t, []string{
		"update directory/EMPTY directory/SUB",
		"update directory/EMPTY directory/SHARE-RECORD",
	}, fake.calls)

	// The shared folder itself is renamed in our own drive. Falling back to moving
	// the files would delete them for everyone.
	fake.calls = nil
	require.NoError(t, f.DirMove(ctx, f, "Share", "mine"))
	assert.Equal(t, []string{"renameItems SHARED_FOLDER::zone::alias"}, fake.calls)

	// Out of the share, and files
	fake.calls = nil
	require.ErrorIs(t, f.DirMove(ctx, f, "Share/empty", "mine2"), fs.ErrorCantDirMove)
	o, err := f.NewObject(ctx, "Share/sub/old.txt")
	require.NoError(t, err)
	_, err = f.Move(ctx, o, "Share/sub/new.txt")
	require.ErrorIs(t, err, fs.ErrorCantMove)
	assert.Empty(t, fake.calls)
}
