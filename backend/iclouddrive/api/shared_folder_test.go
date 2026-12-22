package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsSharedFolderChildID covers the classification used to decide whether an
// item lives inside a folder shared by another Apple ID.
func TestIsSharedFolderChildID(t *testing.T) {
	for _, tc := range []struct {
		name      string
		drivewsid string
		want      bool
	}{
		{"empty", "", false},
		{"folder in shared folder", "FOLDER_IN_SHARED_FOLDER::com.apple.CloudDocs::ABC-123", true},
		{"file in shared folder", "FILE_IN_SHARED_FOLDER::com.apple.CloudDocs::ABC-123", true},
		{"own-zone folder", "FOLDER::com.apple.CloudDocs::ABC-123", false},
		{"own-zone file", "FILE::com.apple.CloudDocs::ABC-123", false},
		{"shared folder itself", "SHARED_FOLDER::com.apple.CloudDocs::ABC-123", false},
		{"garbage without separators", "garbage", false},
		{"prefix without full triple", "FOLDER_IN_SHARED_FOLDER::zone", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsSharedFolderChildID(tc.drivewsid))
		})
	}
}

// TestDriveIDRoundTrip checks Construct/Deconstruct/GetDocIDFromDriveID agree.
func TestDriveIDRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		docType, zone, docid string
	}{
		{"FOLDER", "com.apple.CloudDocs", "ABC-123"},
		{"FILE", "com.apple.CloudDocs", "doc-with-dashes-456"},
		{"FOLDER_IN_SHARED_FOLDER", "com.apple.CloudDocs", "789"},
	} {
		t.Run(tc.docType, func(t *testing.T) {
			id := ConstructDriveID(tc.docid, tc.zone, tc.docType)
			gotType, gotZone, gotDoc := DeconstructDriveID(id)
			assert.Equal(t, tc.docType, gotType)
			assert.Equal(t, tc.zone, gotZone)
			assert.Equal(t, tc.docid, gotDoc)
			assert.Equal(t, tc.docid, GetDocIDFromDriveID(id))
		})
	}
}

// TestDeconstructDriveIDShort documents the fallback for malformed IDs: fewer
// than three components yields empty type/zone and the whole string as the docid.
func TestDeconstructDriveIDShort(t *testing.T) {
	docType, zone, docid := DeconstructDriveID("not-a-drive-id")
	assert.Equal(t, "", docType)
	assert.Equal(t, "", zone)
	assert.Equal(t, "not-a-drive-id", docid)

	// GetDocIDFromDriveID always returns the trailing component.
	assert.Equal(t, "not-a-drive-id", GetDocIDFromDriveID("not-a-drive-id"))
}

// TestSplitName covers the name/extension splitting used when converting raw
// docws enumerate items into DriveItems.
func TestSplitName(t *testing.T) {
	for _, tc := range []struct {
		in, name, ext string
	}{
		{"report.txt", "report", "txt"},
		{"archive.tar.gz", "archive.tar", "gz"},
		{"noext", "noext", ""},
		{"trailingdot.", "trailingdot.", ""},
		{".hidden", "", "hidden"},
		{"", "", ""},
	} {
		t.Run(tc.in, func(t *testing.T) {
			d := &DriveItemRaw{ItemInfo: &DriveItemRawInfo{Name: tc.in}}
			name, ext := d.SplitName()
			assert.Equal(t, tc.name, name)
			assert.Equal(t, tc.ext, ext)
		})
	}
}

// TestIntoDriveItem checks the deterministic DriveItemRaw -> DriveItem conversion
// (as used for items listed via the docws enumerate endpoint).
func TestIntoDriveItem(t *testing.T) {
	raw := &DriveItemRaw{
		ItemID: "ITEM-1",
		ItemInfo: &DriveItemRawInfo{
			Name:       "photo.jpeg",
			Type:       "FILE",
			Version:    "etag-v2",
			Size:       4096,
			ModifiedAt: "1700000000000",
			CreatedAt:  "1600000000000",
		},
	}
	raw.ItemInfo.Urls.URLDownload = "https://example.invalid/download"

	item := raw.IntoDriveItem()
	assert.Equal(t, "ITEM-1", item.Itemid)
	assert.Equal(t, "photo", item.Name)
	assert.Equal(t, "jpeg", item.Extension)
	assert.Equal(t, "photo.jpeg", item.FullName())
	assert.Equal(t, "FILE", item.Type)
	assert.Equal(t, "etag-v2", item.Etag)
	assert.Equal(t, int64(4096), item.Size)
	assert.Equal(t, "https://example.invalid/download", item.DownloadURL())
	assert.False(t, item.IsFolder())
	assert.Equal(t, time.UnixMilli(1700000000000), item.DateModified)
	assert.Equal(t, time.UnixMilli(1600000000000), item.DateCreated)
}

// TestIntoDriveItemBadTimes verifies unparseable timestamps degrade to the zero time.
func TestIntoDriveItemBadTimes(t *testing.T) {
	raw := &DriveItemRaw{
		ItemID:   "ITEM-2",
		ItemInfo: &DriveItemRawInfo{Name: "dir", Type: "FOLDER", ModifiedAt: "", CreatedAt: "nope"},
	}
	item := raw.IntoDriveItem()
	assert.True(t, item.DateModified.IsZero())
	assert.True(t, item.DateCreated.IsZero())
	assert.True(t, item.IsFolder())
}

// TestDocumentDriveID checks the zone defaulting in Document.DriveID.
func TestDocumentDriveID(t *testing.T) {
	withZone := &Document{Type: "FILE", Zone: "owner.zone", DocumentID: "D1"}
	assert.Equal(t, "FILE::owner.zone::D1", withZone.DriveID())

	noZone := &Document{Type: "FILE", DocumentID: "D2"}
	assert.Equal(t, "FILE::com.apple.CloudDocs::D2", noZone.DriveID())
}

// TestReceivedShare checks which items count as shared with us, and that the share
// survives being decoded and sent back.
func TestReceivedShare(t *testing.T) {
	const share = `{"shareName":"s","recordName":"root-record","zoneID":{"zoneName":"zone","ownerRecordName":"owner","zoneType":"REGULAR_CUSTOM_ZONE"}}`
	for _, tc := range []struct {
		id, share string
		want      bool
	}{
		{"SHARED_FOLDER::zone::alias", "TO_ME", true},
		{"FOLDER_IN_SHARED_FOLDER::zone::nested", "TO_ME", true},
		{"FILE_IN_SHARED_FOLDER::zone::file", "TO_ME", true},
		{"FOLDER::zone::mine", "BY_ME", false},
		{"FOLDER::zone::mine", "", false},
		{"SHARED_FOLDER::zone::alias", "BY_ME", false},
	} {
		t.Run(tc.id+" "+tc.share, func(t *testing.T) {
			var item DriveItem
			require.NoError(t, json.Unmarshal([]byte(`{"drivewsid":"`+tc.id+`","share":"`+tc.share+`","shareID":`+share+`}`), &item))
			got := item.ReceivedShare()
			if !tc.want {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			assert.JSONEq(t, share, string(raw))
		})
	}
	assert.Nil(t, (*DriveItem)(nil).ReceivedShare())
}

// TestFolderRecordName checks that the shared folder is addressed by its ID in the
// owner's zone and not by the ID of the alias in our own drive.
func TestFolderRecordName(t *testing.T) {
	share := &ShareID{RecordName: "root-record"}
	assert.Equal(t, "root-record", share.FolderRecordName("SHARED_FOLDER::zone::alias"))
	assert.Equal(t, "nested", share.FolderRecordName("FOLDER_IN_SHARED_FOLDER::zone::nested"))
}
