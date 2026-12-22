package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocumentRecordNames checks that a bare file UUID maps to the upper-cased
// documentContent/documentStructure record names CloudDocs uses for both halves of
// a document.
func TestDocumentRecordNames(t *testing.T) {
	content, structure := documentRecordNames("abc-123")
	assert.Equal(t, "documentContent/ABC-123", content)
	assert.Equal(t, "documentStructure/ABC-123", structure)

	// Already upper-case input is left unchanged.
	content, structure = documentRecordNames("DEF-456")
	assert.Equal(t, "documentContent/DEF-456", content)
	assert.Equal(t, "documentStructure/DEF-456", structure)
}

// TestDirectoryRecordName checks that a bare folder UUID maps to the upper-cased
// directory record name CloudDocs uses for shared-folder child directories.
func TestDirectoryRecordName(t *testing.T) {
	assert.Equal(t, "directory/ABC-123", directoryRecordName("abc-123"))
	assert.Equal(t, "directory/DEF-456", directoryRecordName("DEF-456"))
}

// TestDeleteRecordOperations checks the records/modify delete operations: one per
// record, in content-then-structure order, each carrying its current change tag (an
// unknown tag is sent empty).
func TestDeleteRecordOperations(t *testing.T) {
	content, structure := documentRecordNames("abc-123")
	tags := map[string]string{
		content:   "tag-content",
		structure: "tag-structure",
	}
	ops := deleteRecordOperations(content, structure, tags)

	require.Len(t, ops, 2)
	assert.Equal(t, "delete", ops[0].OperationType)
	assert.Equal(t, content, ops[0].Record.RecordName)
	assert.Equal(t, "tag-content", ops[0].Record.RecordChangeTag)
	assert.Equal(t, "delete", ops[1].OperationType)
	assert.Equal(t, structure, ops[1].Record.RecordName)
	assert.Equal(t, "tag-structure", ops[1].Record.RecordChangeTag)
}

// TestDeleteRecordOperationsMissingTag verifies a record with no looked-up change
// tag gets an empty tag rather than panicking on the map lookup.
func TestDeleteRecordOperationsMissingTag(t *testing.T) {
	content, structure := documentRecordNames("abc-123")
	ops := deleteRecordOperations(content, structure, map[string]string{content: "only-content"})

	require.Len(t, ops, 2)
	assert.Equal(t, "only-content", ops[0].Record.RecordChangeTag)
	assert.Equal(t, "", ops[1].Record.RecordChangeTag)
}

// TestDeleteDirectoryRecordOperation checks the single records/modify delete
// operation used for rmdir of an empty shared sub-directory.
func TestDeleteDirectoryRecordOperation(t *testing.T) {
	dir := directoryRecordName("abc-123")
	ops := deleteDirectoryRecordOperation(dir, map[string]string{dir: "tag-dir"})

	require.Len(t, ops, 1)
	assert.Equal(t, "delete", ops[0].OperationType)
	assert.Equal(t, dir, ops[0].Record.RecordName)
	assert.Equal(t, "tag-dir", ops[0].Record.RecordChangeTag)
}

// TestDeleteRequestJSON locks the wire format of a shared-zone delete: a
// non-atomic records/modify with two delete operations and the bare record names.
func TestDeleteRequestJSON(t *testing.T) {
	content, structure := documentRecordNames("abc-123")
	zone := &CKZoneID{ZoneName: "com.apple.CloudDocs", OwnerRecordName: "_owner", ZoneType: "REGULAR_CUSTOM_ZONE"}
	body := ckModifyRequest{
		Atomic:     false,
		ZoneID:     zone,
		Operations: deleteRecordOperations(content, structure, map[string]string{content: "t1", structure: "t2"}),
	}

	raw, err := json.Marshal(body)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))

	assert.Equal(t, false, got["atomic"])
	ops, ok := got["operations"].([]any)
	require.True(t, ok)
	require.Len(t, ops, 2)

	op0 := ops[0].(map[string]any)
	assert.Equal(t, "delete", op0["operationType"])
	rec0 := op0["record"].(map[string]any)
	assert.Equal(t, "documentContent/ABC-123", rec0["recordName"])
	assert.Equal(t, "t1", rec0["recordChangeTag"])
	// A delete carries only the record name + change tag; no fields/parent are emitted.
	_, hasFields := rec0["fields"]
	assert.False(t, hasFields)
	_, hasParent := rec0["parent"]
	assert.False(t, hasParent)
}

// TestDeleteDirectoryRequestJSON locks the wire format for shared-directory
// rmdir: a non-atomic records/modify with one delete operation for directory/<uuid>.
func TestDeleteDirectoryRequestJSON(t *testing.T) {
	dir := directoryRecordName("abc-123")
	zone := &CKZoneID{ZoneName: "com.apple.CloudDocs", OwnerRecordName: "_owner", ZoneType: "REGULAR_CUSTOM_ZONE"}
	body := ckModifyRequest{
		Atomic:     false,
		ZoneID:     zone,
		Operations: deleteDirectoryRecordOperation(dir, map[string]string{dir: "td"}),
	}

	raw, err := json.Marshal(body)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))

	assert.Equal(t, false, got["atomic"])
	ops, ok := got["operations"].([]any)
	require.True(t, ok)
	require.Len(t, ops, 1)

	op0 := ops[0].(map[string]any)
	assert.Equal(t, "delete", op0["operationType"])
	rec0 := op0["record"].(map[string]any)
	assert.Equal(t, "directory/ABC-123", rec0["recordName"])
	assert.Equal(t, "td", rec0["recordChangeTag"])
	_, hasFields := rec0["fields"]
	assert.False(t, hasFields)
	_, hasParent := rec0["parent"]
	assert.False(t, hasParent)
}

// TestLookupRecordTags extracts current change tags from lookup results before a
// delete request. It intentionally keeps unknown records out of the map.
func TestLookupRecordTags(t *testing.T) {
	tags := lookupRecordTags([]ckRecord{
		{RecordName: "directory/A", RecordChangeTag: "ta"},
		{RecordName: "documentStructure/B", RecordChangeTag: "tb"},
	})
	assert.Equal(t, map[string]string{"directory/A": "ta", "documentStructure/B": "tb"}, tags)
}

// TestCheckRecordErrors documents how CloudKit per-record failures are surfaced
// from records/modify responses.
func TestCheckRecordErrors(t *testing.T) {
	require.NoError(t, checkRecordErrors("op", []ckRecord{{RecordName: "directory/A"}}))

	err := checkRecordErrors("op", []ckRecord{{
		RecordName:      "directory/A",
		Reason:          "not allowed",
		ServerErrorCode: "ACCESS_DENIED",
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "op failed for directory/A: not allowed (ACCESS_DENIED)")
}

// TestDocumentBaseHash checks the basehash stored with the name of a document:
// base64(SHA256(basename)) with the extension stripped.
func TestDocumentBaseHash(t *testing.T) {
	// base64(sha256("report")), computed independently.
	const reportHash = "hF6RgxMZ6JxNZWvbgMJ4rAmnIw1h5d/S4bH7tDasiRc="
	assert.Equal(t, reportHash, documentBaseHash("report"))
	// The (single) extension is stripped before hashing, so "report" and
	// "report.<ext>" collide.
	assert.Equal(t, reportHash, documentBaseHash("report.txt"))
	assert.Equal(t, reportHash, documentBaseHash("report.pdf"))
	assert.Equal(t, reportHash, documentBaseHash("report.tar"))

	// Only the FINAL extension is stripped (matches strings.LastIndexByte), so
	// "report.tar.gz" hashes "report.tar", not "report".
	assert.NotEqual(t, reportHash, documentBaseHash("report.tar.gz"))
}

// TestDocumentBaseHashEdgeCases documents the dot-handling: a leading dot is part of
// the name (LastIndexByte must be > 0 to strip), and a name with no dot is hashed
// whole.
func TestDocumentBaseHashEdgeCases(t *testing.T) {
	// base64(sha256("noext")), computed independently.
	const noextHash = "yEfweOKyUPB5TsC6TUTlFvSAkkD+MQJM3r9XArkpbTk="
	// No dot: the name is hashed whole.
	assert.Equal(t, noextHash, documentBaseHash("noext"))
	// Stripping the trailing extension makes "noext.txt" collide with "noext".
	assert.Equal(t, noextHash, documentBaseHash("noext.txt"))
	// A leading dot is NOT stripped (index 0 is not > 0), so a dotfile keeps its
	// full name and differs from the same text without the leading dot.
	assert.NotEqual(t, documentBaseHash(".hidden"), documentBaseHash("hidden"))
}

// TestDocumentNameParts checks the name splitting used when rewriting a
// temporary upload to its final CloudDocs name.
func TestDocumentNameParts(t *testing.T) {
	for _, tc := range []struct {
		leaf, base, ext string
	}{
		{"report.txt", "report", "txt"},
		{"archive.tar.gz", "archive.tar", "gz"},
		{"noext", "noext", ""},
		{"trailingdot.", "trailingdot.", ""},
		{".hidden", ".hidden", ""},
	} {
		t.Run(tc.leaf, func(t *testing.T) {
			base, ext := documentNameParts(tc.leaf)
			assert.Equal(t, tc.base, base)
			assert.Equal(t, tc.ext, ext)
		})
	}
}

// TestDocumentNameFields checks the CloudDocs structure fields used to rename a
// temporary upload during re-parenting.
func TestDocumentNameFields(t *testing.T) {
	fields := documentNameFields("report.txt")

	assert.Equal(t, "hF6RgxMZ6JxNZWvbgMJ4rAmnIw1h5d/S4bH7tDasiRc=", fields["basehash"].Value)
	assert.Equal(t, "BYTES", fields["basehash"].Type)
	assert.Equal(t, "cmVwb3J0", fields["encryptedBasename"].Value)
	assert.Equal(t, "ENCRYPTED_BYTES", fields["encryptedBasename"].Type)
	assert.Equal(t, "txt", fields["extension"].Value)
	assert.Equal(t, "STRING", fields["extension"].Type)
}

// TestDirectoryNameFields checks the CloudDocs structure fields used to rename a
// directory record. Directories store the full leaf as encryptedBasename and do
// not split an extension from dotted names.
func TestDirectoryNameFields(t *testing.T) {
	fields := directoryNameFields("folder.with.dots")

	assert.Equal(t, "bGIwGmiW/8Lo4S6RFBn4jVMGnKD/ML/SVJ1bQrpDI8Y=", fields["basehash"].Value)
	assert.Equal(t, "BYTES", fields["basehash"].Type)
	assert.Equal(t, "Zm9sZGVyLndpdGguZG90cw==", fields["encryptedBasename"].Value)
	assert.Equal(t, "ENCRYPTED_BYTES", fields["encryptedBasename"].Type)
	_, ok := fields["extension"]
	assert.False(t, ok)
}

// TestCloudDocsServiceErrors checks that a missing service or share is an error
// rather than a request to the wrong zone.
func TestCloudDocsServiceErrors(t *testing.T) {
	share := &ShareID{ZoneID: CKZoneID{ZoneName: "zone", OwnerRecordName: "owner"}}
	c := &Client{Session: NewSession()}
	_, err := c.CloudDocsService(nil, nil, share)
	require.ErrorContains(t, err, "ckdatabasews")

	c.Session.AccountInfo.Webservices = map[string]*webService{"ckdatabasews": {URL: "https://example.invalid"}}
	for _, bad := range []*ShareID{nil, {}, {ZoneID: CKZoneID{ZoneName: "zone"}}} {
		_, err = c.CloudDocsService(nil, nil, bad)
		require.ErrorContains(t, err, "unknown share")
	}
	cd, err := c.CloudDocsService(nil, nil, share)
	require.NoError(t, err)
	assert.Equal(t, &share.ZoneID, cd.zone)
}

// TestCloudDocsRetry checks that only the operations rejected because of a
// concurrent change are retried.
func TestCloudDocsRetry(t *testing.T) {
	const (
		busy    = `"serverErrorCode":"TRY_AGAIN_LATER","reason":"Op-Lock failed"`
		partial = `"serverErrorCode":"ATOMIC_ERROR","reason":"Atomic failure"`
		denied  = `"serverErrorCode":"ACCESS_DENIED","reason":"denied"`
		content = `"recordName":"documentContent/ID"`
		structr = `"recordName":"documentStructure/ID"`
		both    = "documentContent/ID documentStructure/ID "
	)
	for _, test := range []struct {
		name    string
		replies []string
		want    []string
		wantErr string
	}{
		{"both", []string{`{` + content + `,` + busy + `},{` + structr + `,` + busy + `}`, ``}, []string{both, both}, ""},
		{"one", []string{`{` + content + `},{` + structr + `,` + busy + `}`, `{` + structr + `,` + busy + `}`, ``}, []string{both, "documentStructure/ID ", "documentStructure/ID "}, ""},
		{"atomic", []string{`{` + content + `,` + partial + `},{` + structr + `,` + busy + `}`, ``}, []string{both, both}, ""},
		{"atomic denied", []string{`{` + content + `,` + partial + `},{` + structr + `,` + denied + `}`}, []string{both}, "ACCESS_DENIED"},
		{"denied", []string{`{` + content + `,` + busy + `},{` + structr + `,` + denied + `}`}, []string{both}, "ACCESS_DENIED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/database/1/com.apple.clouddocs/production/shared/records/lookup" {
					_, _ = io.WriteString(w, `{"records":[]}`)
					return
				}
				var req ckModifyRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				names := ""
				for _, op := range req.Operations {
					names += op.Record.RecordName + " "
				}
				if !assert.Less(t, len(got), len(test.replies)) {
					return
				}
				_, _ = io.WriteString(w, `{"records":[`+test.replies[len(got)]+`]}`)
				got = append(got, names)
			}))
			defer server.Close()
			cd := &CloudDocs{
				icloud: &Client{Session: NewSession()},
				url:    server.URL,
				zone:   &CKZoneID{},
				pacer:  fs.NewPacer(context.Background(), pacer.NewDefault(pacer.MinSleep(time.Microsecond))),
				shouldRetry: func(ctx context.Context, resp *http.Response, err error) (bool, error) {
					return false, err
				},
			}
			err := cd.DeleteFile(t.Context(), "id")
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

// TestSharedWritesOneAtATime checks that changes in a shared folder aren't sent in
// parallel, as the server rejects them.
func TestSharedWritesOneAtATime(t *testing.T) {
	var active, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/database/1/com.apple.clouddocs/production/shared/records/lookup" {
			_, _ = io.WriteString(w, `{"records":[]}`)
			return
		}
		assert.Equal(t, int32(1), active.Add(1), r.URL.Path)
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		writes.Add(1)
		switch r.URL.Path {
		case "/createFolders":
			_, _ = io.WriteString(w, `{"folders":[{"status":"OK"}]}`)
		case "/ws/zone/update/shared/owner":
			_, _ = io.WriteString(w, `{"results":[{"document":{}}]}`)
		default:
			_, _ = io.WriteString(w, `{"records":[]}`)
		}
	}))
	defer server.Close()

	const folder = "SHARED_FOLDER::zone::alias"
	share := &ShareID{RecordName: "root", ZoneID: CKZoneID{ZoneName: "zone", OwnerRecordName: "owner"}}
	c := &Client{Session: NewSession()}
	c.Session.AccountInfo.Webservices = map[string]*webService{"ckdatabasews": {URL: server.URL}}
	d := &DriveService{icloud: c, endpoint: server.URL, docsEndpoint: server.URL}
	d.sharedFolders.Store(folder, share)
	p := fs.NewPacer(t.Context(), pacer.NewDefault(pacer.MinSleep(time.Microsecond)))
	shouldRetry := func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		return false, err
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			cd, err := c.CloudDocsService(p, shouldRetry, share)
			if assert.NoError(t, err) {
				assert.NoError(t, cd.DeleteFile(t.Context(), "id"))
			}
		})
		wg.Go(func() {
			_, _, err := d.CreateNewFolderByDriveID(t.Context(), folder, "new")
			assert.NoError(t, err)
		})
		wg.Go(func() {
			info := NewUpdateFileInfo()
			_, _, err := d.UpdateFile(t.Context(), &info, folder)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, int32(12), writes.Load())
}
