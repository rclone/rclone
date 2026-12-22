package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/rest"
)

// CloudDocs is a thin CloudKit (ckdatabasews) client for the com.apple.clouddocs
// container, shared database. It is used to move and delete items inside a folder
// shared by another Apple ID, and to rename the new version of a file when
// overwriting one. The drivews trash and move endpoints only work in our own zone.
//
// Every request goes through the backend pacer (rate-limit / retry), and re-auths
// on a 401/421/423 once, exactly like the rest of the api package.
type CloudDocs struct {
	icloud      *Client
	url         string
	zone        *CKZoneID
	pacer       *fs.Pacer
	shouldRetry ShouldRetryFunc
}

// CKZoneID identifies a CloudKit zone.
type CKZoneID struct {
	ZoneName        string `json:"zoneName"`
	OwnerRecordName string `json:"ownerRecordName"`
	ZoneType        string `json:"zoneType,omitempty"`
}

// CloudDocsService returns a CloudDocs client for the zone the share is in.
// The pacer and shouldRetry are threaded through so every ckdatabasews request is
// rate-limited and retried like the rest of the package.
func (c *Client) CloudDocsService(pacer *fs.Pacer, shouldRetry ShouldRetryFunc, share *ShareID) (*CloudDocs, error) {
	ws := c.Session.AccountInfo.Webservices["ckdatabasews"]
	if ws == nil || ws.URL == "" {
		return nil, errors.New("can't change items in a shared folder: account has no ckdatabasews service")
	}
	if share == nil || share.ZoneID.ZoneName == "" || share.ZoneID.OwnerRecordName == "" {
		return nil, errors.New("can't change items in a shared folder: unknown share")
	}
	return &CloudDocs{icloud: c, url: ws.URL, zone: &share.ZoneID, pacer: pacer, shouldRetry: shouldRetry}, nil
}

// request POSTs body to the shared ckdatabasews endpoint sub (e.g. "records/modify")
// and decodes the JSON reply into response. The call is rate-limited and retried by
// the pacer, and re-authenticates once on a 401/421/423.
func (cd *CloudDocs) request(ctx context.Context, sub string, body, response any) error {
	post := cd.poster(ctx, sub)
	return cd.pacer.Call(func() (bool, error) {
		return post(body, response)
	})
}

// poster returns a function which makes a single attempt at a request, for use in a
// pacer call. It returns whether the request should be retried.
func (cd *CloudDocs) poster(ctx context.Context, sub string) func(body, response any) (bool, error) {
	rootURL := fmt.Sprintf("%s/database/1/com.apple.clouddocs/production/shared/%s?remapEnums=true&getCurrentSyncToken=true", cd.url, sub)
	reauthDone := false
	return func(body, response any) (bool, error) {
		// The body reader is consumed on each attempt, so rebuild it every time.
		reader, err := IntoReader(body)
		if err != nil {
			return false, err
		}
		opts := rest.Opts{
			Method:       "POST",
			RootURL:      rootURL,
			ExtraHeaders: cd.icloud.Session.GetHeaders(map[string]string{"Content-Type": "text/plain"}),
			Body:         reader,
		}
		resp, err := cd.icloud.Session.Request(ctx, opts, nil, response)
		if !reauthDone && err != nil && resp != nil && (resp.StatusCode == 401 || resp.StatusCode == 421 || resp.StatusCode == 423) {
			reauthDone = true
			if authErr := cd.icloud.Authenticate(ctx); authErr != nil {
				return false, authErr
			}
			if cd.icloud.Session.Requires2FA() {
				return false, errors.New("trust token expired, please reauth")
			}
			if reader, err = IntoReader(body); err != nil {
				return false, err
			}
			opts.Body = reader
			resp, err = cd.icloud.Session.Request(ctx, opts, nil, response)
		}
		return cd.shouldRetry(ctx, resp, err)
	}
}

// ckRecordRef names a single record, for records/lookup.
type ckRecordRef struct {
	RecordName string `json:"recordName"`
}

// ckLookupRequest is the body of a records/lookup request.
type ckLookupRequest struct {
	ZoneID  *CKZoneID     `json:"zoneID"`
	Records []ckRecordRef `json:"records"`
}

// ckRecord is the subset of a CloudKit record we read back.
type ckRecord struct {
	RecordName      string `json:"recordName"`
	RecordChangeTag string `json:"recordChangeTag"`
	Reason          string `json:"reason"`
	ServerErrorCode string `json:"serverErrorCode"`
	Deleted         bool   `json:"deleted"`
}

// ckRecordsResponse is the reply to records/lookup and records/modify.
type ckRecordsResponse struct {
	Records []ckRecord `json:"records"`
}

func (cd *CloudDocs) lookup(ctx context.Context, recordNames ...string) ([]ckRecord, error) {
	refs := make([]ckRecordRef, 0, len(recordNames))
	for _, rn := range recordNames {
		refs = append(refs, ckRecordRef{RecordName: rn})
	}
	var out ckRecordsResponse
	if err := cd.request(ctx, "records/lookup", ckLookupRequest{ZoneID: cd.zone, Records: refs}, &out); err != nil {
		return nil, err
	}
	return out.Records, nil
}

// ckReference is a CloudKit record reference, used both as a field value (with an
// action) and as a record's parent pointer (recordName only).
type ckReference struct {
	RecordName string    `json:"recordName"`
	Action     string    `json:"action,omitempty"`
	ZoneID     *CKZoneID `json:"zoneID,omitempty"`
}

// ckField is a typed CloudKit field value.
type ckField struct {
	Value any    `json:"value"`
	Type  string `json:"type,omitempty"`
}

// ckRecordModify is a record carried by a records/modify operation. Only the fields
// relevant to the operation are populated (delete needs just the name + change tag).
type ckRecordModify struct {
	RecordName      string             `json:"recordName"`
	RecordType      string             `json:"recordType,omitempty"`
	RecordChangeTag string             `json:"recordChangeTag,omitempty"`
	Fields          map[string]ckField `json:"fields,omitempty"`
	Parent          *ckReference       `json:"parent,omitempty"`
}

// ckOperation is a single operation within a records/modify request.
type ckOperation struct {
	OperationType string         `json:"operationType"`
	Record        ckRecordModify `json:"record"`
}

// ckModifyRequest is the body of a records/modify request.
type ckModifyRequest struct {
	Atomic     bool          `json:"atomic"`
	ZoneID     *CKZoneID     `json:"zoneID"`
	Operations []ckOperation `json:"operations"`
}

// modify runs ops with records/modify.
//
// The server may reject a change made at the same time as another one in the zone,
// for instance by the owner of the folder. It reports that for each record with HTTP
// status 200, so retry the operations it rejected. ATOMIC_ERROR means that a record
// was left alone because another one in the request failed.
func (cd *CloudDocs) modify(ctx context.Context, operation string, atomic bool, ops []ckOperation) error {
	post := cd.poster(ctx, "records/modify")
	return cd.pacer.Call(func() (bool, error) {
		var out ckRecordsResponse
		cd.icloud.sharedWriteMu.Lock()
		defer cd.icloud.sharedWriteMu.Unlock()
		retry, err := post(ckModifyRequest{Atomic: atomic, ZoneID: cd.zone, Operations: ops}, &out)
		if err != nil {
			return retry, err
		}
		rejected := map[string]bool{}
		var failed []ckRecord
		for _, r := range out.Records {
			switch r.ServerErrorCode {
			case "":
			case "TRY_AGAIN_LATER", "THROTTLED", "ATOMIC_ERROR":
				rejected[r.RecordName] = true
			default:
				failed = append(failed, r)
			}
		}
		if err := checkRecordErrors(operation, failed); err != nil {
			return false, err
		}
		var again []ckOperation
		for _, op := range ops {
			if rejected[op.Record.RecordName] {
				again = append(again, op)
			}
		}
		ops = again
		return len(again) > 0, checkRecordErrors(operation, out.Records)
	})
}

// ReparentStructure moves the documentStructure/<uuid> record under a new parent
// directory/<targetDirUUID>, within the shared zone, and sets its visible leaf
// name. The matching documentContent/<uuid> follows automatically (its parent is
// the structure).
//
// uuid is the bare record UUID (the document ID of the file, which CloudDocs
// reuses as the structure/content record name). The current
// recordChangeTag is fetched automatically.
func (cd *CloudDocs) ReparentStructure(ctx context.Context, uuid, targetDirUUID, leaf string) error {
	return cd.reparent(ctx, "documentStructure/"+strings.ToUpper(uuid), targetDirUUID, documentNameFields(leaf))
}

// ReparentDirectory moves the directory/<uuid> record under a new parent
// directory/<targetDirUUID>, within the shared zone, and sets its visible leaf
// name. It is the folder counterpart of ReparentStructure.
func (cd *CloudDocs) ReparentDirectory(ctx context.Context, uuid, targetDirUUID, leaf string) error {
	return cd.reparent(ctx, directoryRecordName(uuid), targetDirUUID, directoryNameFields(leaf))
}

// reparent issues the records/modify "update" that moves recordName under
// directory/<targetDirUUID> and sets its name fields. The record must already
// carry a PCS key (i.e. already live in the owner's zone); the server re-chains
// PCS to the new parent. Both document-structure and directory records are
// CloudKit recordType "structure".
func (cd *CloudDocs) reparent(ctx context.Context, recordName, targetDirUUID string, fields map[string]ckField) error {
	recs, err := cd.lookup(ctx, recordName)
	if err != nil {
		return err
	}
	if len(recs) == 0 || recs[0].RecordChangeTag == "" {
		reason := "not found"
		if len(recs) > 0 && recs[0].Reason != "" {
			reason = recs[0].Reason
		}
		return fmt.Errorf("clouddocs: could not look up %s: %s", recordName, reason)
	}
	dirRecordName := directoryRecordName(targetDirUUID)
	fields["parent"] = ckField{
		Type: "REFERENCE",
		Value: ckReference{
			RecordName: dirRecordName,
			Action:     "VALIDATE",
			ZoneID:     cd.zone,
		},
	}
	return cd.modify(ctx, "clouddocs re-parent", true, []ckOperation{{
		OperationType: "update",
		Record: ckRecordModify{
			RecordName:      recordName,
			RecordType:      "structure",
			RecordChangeTag: recs[0].RecordChangeTag,
			Fields:          fields,
			Parent:          &ckReference{RecordName: dirRecordName},
		},
	}})
}

// documentRecordNames returns the documentContent and documentStructure record
// names for a bare file UUID. CloudDocs reuses the same UUID (upper-cased) for both
// halves of a document.
func documentRecordNames(uuid string) (content, structure string) {
	uuid = strings.ToUpper(uuid)
	return "documentContent/" + uuid, "documentStructure/" + uuid
}

// directoryRecordName returns the directory record name for a bare folder UUID.
func directoryRecordName(uuid string) string {
	return "directory/" + strings.ToUpper(uuid)
}

// deleteRecordOperations builds the records/modify "delete" operations for a
// document's content and structure records, attaching each record's current change
// tag (a missing tag is sent empty, which the server tolerates for a delete).
func deleteRecordOperations(contentRec, structRec string, tags map[string]string) []ckOperation {
	ops := make([]ckOperation, 0, 2)
	for _, rn := range []string{contentRec, structRec} {
		ops = append(ops, ckOperation{
			OperationType: "delete",
			Record:        ckRecordModify{RecordName: rn, RecordChangeTag: tags[rn]},
		})
	}
	return ops
}

func deleteDirectoryRecordOperation(directoryRec string, tags map[string]string) []ckOperation {
	return []ckOperation{{
		OperationType: "delete",
		Record:        ckRecordModify{RecordName: directoryRec, RecordChangeTag: tags[directoryRec]},
	}}
}

func lookupRecordTags(records []ckRecord) map[string]string {
	tags := map[string]string{}
	for _, r := range records {
		tags[r.RecordName] = r.RecordChangeTag
	}
	return tags
}

func checkRecordErrors(operation string, records []ckRecord) error {
	for _, r := range records {
		if r.ServerErrorCode != "" {
			return fmt.Errorf("%s failed for %s: %s (%s)", operation, r.RecordName, r.Reason, r.ServerErrorCode)
		}
	}
	return nil
}

// DeleteFile deletes the documentStructure/documentContent pair for the given
// record UUID from the shared zone. Used to remove or overwrite files that live
// inside a shared sub-folder, which the drivews trash endpoint cannot touch.
func (cd *CloudDocs) DeleteFile(ctx context.Context, uuid string) error {
	contentRec, structRec := documentRecordNames(uuid)
	recs, err := cd.lookup(ctx, contentRec, structRec)
	if err != nil {
		return err
	}
	ops := deleteRecordOperations(contentRec, structRec, lookupRecordTags(recs))
	return cd.modify(ctx, "clouddocs delete file", false, ops)
}

// DeleteDirectory deletes an empty directory/<uuid> record from the shared zone.
// It is used for rmdir of shared sub-directories; callers must verify emptiness
// first because this is not a recursive purge operation.
func (cd *CloudDocs) DeleteDirectory(ctx context.Context, uuid string) error {
	dirRec := directoryRecordName(uuid)
	recs, err := cd.lookup(ctx, dirRec)
	if err != nil {
		return err
	}
	ops := deleteDirectoryRecordOperation(dirRec, lookupRecordTags(recs))
	return cd.modify(ctx, "clouddocs delete directory", false, ops)
}

// documentBaseHash returns the CloudKit "basehash" field value for a file: the
// base64 of SHA256 over the basename with its extension stripped.
func documentBaseHash(leaf string) string {
	basename, _ := documentNameParts(leaf)
	return nameBaseHash(basename)
}

func directoryBaseHash(leaf string) string {
	return nameBaseHash(leaf)
}

func nameBaseHash(name string) string {
	sum := sha256.Sum256([]byte(name))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func documentNameParts(leaf string) (basename, extension string) {
	if strings.HasSuffix(leaf, ".") {
		return leaf, ""
	}
	if i := strings.LastIndexByte(leaf, '.'); i > 0 {
		return leaf[:i], leaf[i+1:]
	}
	return leaf, ""
}

func documentNameFields(leaf string) map[string]ckField {
	basename, extension := documentNameParts(leaf)
	return map[string]ckField{
		"basehash": {
			Value: documentBaseHash(leaf),
			Type:  "BYTES",
		},
		"encryptedBasename": {
			Value: base64.StdEncoding.EncodeToString([]byte(basename)),
			Type:  "ENCRYPTED_BYTES",
		},
		"extension": {
			Value: extension,
			Type:  "STRING",
		},
	}
}

func directoryNameFields(leaf string) map[string]ckField {
	return map[string]ckField{
		"basehash": {
			Value: directoryBaseHash(leaf),
			Type:  "BYTES",
		},
		"encryptedBasename": {
			Value: base64.StdEncoding.EncodeToString([]byte(leaf)),
			Type:  "ENCRYPTED_BYTES",
		},
	}
}
