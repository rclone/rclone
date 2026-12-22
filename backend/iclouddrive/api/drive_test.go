package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestZoneFromDriveID(t *testing.T) {
	for _, test := range []struct {
		name string
		id   string
		want string
	}{
		{"app container", "FOLDER::iCloud.md.obsidian::documents#o2v", "iCloud.md.obsidian"},
		{"another app container", "FOLDER::com.apple.Pages::documents#7qt", "com.apple.Pages"},
		{"ordinary folder", "FOLDER::com.apple.CloudDocs::B847FE2D", "com.apple.CloudDocs"},
		{"file in a container", "FILE::iCloud.md.obsidian::abc123", "iCloud.md.obsidian"},
		{"no zone", "root", defaultZone},
		{"empty", "", defaultZone},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, ZoneFromDriveID(test.id))
		})
	}
}

func TestZoneFromDriveIDRoundTrip(t *testing.T) {
	id := ConstructDriveID("abc123", "iCloud.md.obsidian", "FILE")
	assert.Equal(t, "FILE::iCloud.md.obsidian::abc123", id)
	assert.Equal(t, "iCloud.md.obsidian", ZoneFromDriveID(id))
}

func testDrive(t *testing.T, handler http.HandlerFunc) *DriveService {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &DriveService{icloud: &Client{Session: NewSession()}, endpoint: server.URL, docsEndpoint: server.URL}
}

func TestSharedFolderListing(t *testing.T) {
	const share = `{"shareName":"s","recordName":"root-record","zoneID":{"zoneName":"zone","ownerRecordName":"owner"}}`
	const nested = "FOLDER_IN_SHARED_FOLDER::zone::nested"
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/retrieveItemDetailsInFolders", r.URL.Path)
		var request []struct {
			ID    string          `json:"drivewsid"`
			Share json.RawMessage `json:"shareID"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) || !assert.Len(t, request, 1) {
			return
		}
		switch request[0].ID {
		case "SHARED_FOLDER::zone::alias":
			assert.Empty(t, request[0].Share)
			_, _ = io.WriteString(w, `[{"items":[{"type":"FOLDER","drivewsid":"`+nested+`","share":"TO_ME","shareID":`+share+`}]}]`)
		case nested:
			assert.JSONEq(t, share, string(request[0].Share))
			_, _ = io.WriteString(w, `[{"items":[]}]`)
		default:
			t.Errorf("unexpected folder %q", request[0].ID)
		}
	})
	root, _, err := d.GetItemByDriveID(t.Context(), "SHARED_FOLDER::zone::alias", true)
	require.NoError(t, err)
	require.Len(t, root.Items, 1)
	_, _, err = d.GetItemByDriveID(t.Context(), root.Items[0].Drivewsid, true)
	require.NoError(t, err)
}

func TestDriveUploadRoutes(t *testing.T) {
	const sharedID = `{"shareName":"s","recordName":"root-record","zoneID":{"zoneName":"zone","ownerRecordName":"owner"}}`
	for _, tc := range []struct {
		name, id, share, parent, upload, update, download string
	}{
		{"alias", "SHARED_FOLDER::zone::alias", "TO_ME", "root-record", "upload/web/owner/root-record", "update/shared/owner", "download/by_id/owner"},
		{"nested", "FOLDER_IN_SHARED_FOLDER::zone::nested", "TO_ME", "nested", "upload/web/owner/root-record", "update/shared/owner", "download/by_id/owner"},
		{"owned", "FOLDER::zone::mine", "BY_ME", "mine", "upload/web", "update/documents", "download/by_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/retrieveItemDetailsInFolders":
					_, _ = io.WriteString(w, `[{"items":[{"type":"FOLDER","drivewsid":"`+tc.id+`","share":"`+tc.share+`","shareID":`+sharedID+`}]}]`)
				case "/ws/zone/" + tc.upload:
					assert.Equal(t, http.MethodPost, r.Method)
					_, _ = io.WriteString(w, `[{"document_id":"new"}]`)
				case "/ws/zone/" + tc.update:
					var body UpdateFileInfo
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, tc.parent, body.Path.StartingDocumentID)
					assert.Equal(t, "new", body.DocumentID)
					_, _ = io.WriteString(w, `{"results":[{"document":{"document_id":"new","type":"FILE"}}]}`)
				case "/ws/zone/" + tc.download:
					assert.Equal(t, "new", r.URL.Query().Get("document_id"))
					_, _ = io.WriteString(w, `{"data_token":{"url":"https://example.invalid/file"}}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			ctx := t.Context()
			_, _, err := d.GetItemByDriveID(ctx, "FOLDER::zone::root", true)
			require.NoError(t, err)
			upload, _, err := d.CreateUpload(ctx, 1, "file", tc.id)
			require.NoError(t, err)
			info := NewUpdateFileInfo()
			info.DocumentID = upload.DocumentID
			info.Path.StartingDocumentID = GetDocIDFromDriveID(tc.id)
			item, _, err := d.UpdateFile(ctx, &info, tc.id)
			require.NoError(t, err)
			if tc.share == "TO_ME" {
				assert.Equal(t, "FILE_IN_SHARED_FOLDER::zone::new", item.Drivewsid)
			}
			url, _, err := d.GetDownloadURLByDriveID(ctx, item.Drivewsid, item.ReceivedShare())
			require.NoError(t, err)
			assert.Equal(t, "https://example.invalid/file", url)
		})
	}
}

func TestDriveIncompleteResponses(t *testing.T) {
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/zone/upload/web" {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	_, _, err := d.GetDownloadURLByDriveID(t.Context(), "FILE::zone::id", nil)
	require.Error(t, err)
	_, _, err = d.CreateUpload(t.Context(), 1, "file", "FOLDER::zone::id")
	require.Error(t, err)
	_, _, err = d.UpdateFile(t.Context(), &UpdateFileInfo{}, "FOLDER::zone::id")
	require.Error(t, err)
}

func TestCreateFolderInShare(t *testing.T) {
	const parent = "SHARED_FOLDER::zone::alias"
	const child = "FOLDER_IN_SHARED_FOLDER::zone::new"
	const share = `{"shareName":"s","recordName":"root","zoneID":{"zoneName":"zone","ownerRecordName":"owner"}}`
	d := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			_, _ = io.WriteString(w, `[{"items":[{"type":"FOLDER","drivewsid":"`+parent+`","share":"TO_ME","shareID":`+share+`}]}]`)
		case "/createFolders":
			var req struct {
				Destination string          `json:"destinationDrivewsId"`
				Share       json.RawMessage `json:"shareID"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, parent, req.Destination)
			assert.JSONEq(t, share, string(req.Share))
			_, _ = io.WriteString(w, `{"folders":[{"status":"OK","type":"FOLDER","drivewsid":"`+child+`"}]}`)
		case "/ws/zone/upload/web/owner/root":
			_, _ = io.WriteString(w, `[{"document_id":"first"}]`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	_, _, err := d.GetItemByDriveID(ctx, "FOLDER::zone::root", true)
	require.NoError(t, err)
	folder, _, err := d.CreateNewFolderByDriveID(ctx, parent, "new")
	require.NoError(t, err)
	_, _, err = d.CreateUpload(ctx, 1, "first", folder.Drivewsid)
	require.NoError(t, err)
}
