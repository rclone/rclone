// Package api has type definitions for the harbor0 HTTP API.
//
// The full API is described in docs/openapi.json in
// https://github.com/anirban1809/harbor0-clients
package api

import (
	"fmt"
	"time"
)

// Item is a file or folder in My Drive.
type Item struct {
	ID               string  `json:"id"`
	ParentID         *string `json:"parentId"`
	Type             string  `json:"type"` // FILE or FOLDER
	Name             string  `json:"name"`
	MimeType         *string `json:"mimeType"`
	SizeBytes        int64   `json:"sizeBytes"`
	CurrentVersionID *string `json:"currentVersionId"`
	Revision         int64   `json:"revision"`
	CreatedAt        string  `json:"createdAt"`
	UpdatedAt        string  `json:"updatedAt"`
	DeletedAt        *string `json:"deletedAt"`
	ContentHash      *string `json:"contentHash"`
	ModifiedAt       *string `json:"modifiedAt"`
	BackupRootID     string  `json:"backupRootId"`
	// Encrypted is set when the current version was end-to-end encrypted:
	// SizeBytes and ContentHash then describe the stored ciphertext.
	Encrypted bool `json:"encrypted"`
}

// Item types
const (
	TypeFile   = "FILE"
	TypeFolder = "FOLDER"
)

// ModTime is the client's modification time when one was recorded, else when
// the item last changed on the server.
func (i *Item) ModTime() time.Time {
	for _, s := range []*string{i.ModifiedAt, &i.UpdatedAt} {
		if s != nil && *s != "" {
			if t, err := time.Parse(time.RFC3339Nano, *s); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// ItemResponse wraps a single item.
type ItemResponse struct {
	Item Item `json:"item"`
}

// ListResponse is one page of a folder listing.
type ListResponse struct {
	Items      []Item  `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// CreateFolder is the body of POST /v1/drive/folders.
type CreateFolder struct {
	OperationID string  `json:"operationId"`
	ParentID    *string `json:"parentId"`
	Name        string  `json:"name"`
}

// Mutation is the body of trash and permanent delete.
type Mutation struct {
	OperationID  string `json:"operationId"`
	BaseRevision int64  `json:"baseRevision"`
	Name         string `json:"name,omitempty"`
}

// MoveRequest is the body of POST /v1/drive/items/:id/move.
type MoveRequest struct {
	OperationID  string  `json:"operationId"`
	BaseRevision int64   `json:"baseRevision"`
	ParentID     *string `json:"parentId"`
	Name         string  `json:"name,omitempty"`
}

// SetModified is the body of PATCH /v1/drive/items/:id/modified.
type SetModified struct {
	BaseRevision int64  `json:"baseRevision"`
	ModifiedAt   string `json:"modifiedAt"`
}

// CreateUpload is the body of POST /v1/uploads.
type CreateUpload struct {
	OperationID  string  `json:"operationId"`
	ParentID     *string `json:"parentId"`
	Name         string  `json:"name"`
	SizeBytes    int64   `json:"sizeBytes"`
	MimeType     string  `json:"mimeType,omitempty"`
	ContentHash  string  `json:"contentHash,omitempty"`
	DriveItemID  string  `json:"driveItemId,omitempty"`
	BaseRevision int64   `json:"baseRevision,omitempty"`
	ModifiedAt   string  `json:"modifiedAt,omitempty"`
	Encrypted    bool    `json:"encrypted,omitempty"`
}

// Upload describes a multipart upload in progress.
type Upload struct {
	ID                string `json:"id"`
	State             string `json:"state"`
	PartSizeBytes     int64  `json:"partSizeBytes"`
	ExpectedSizeBytes int64  `json:"expectedSizeBytes"`
	ExpiresAt         string `json:"expiresAt"`
}

// UploadResponse is returned when an upload is created.
type UploadResponse struct {
	Upload Upload `json:"upload"`
}

// SignParts is the body of POST /v1/uploads/:id/parts.
type SignParts struct {
	PartNumbers []int `json:"partNumbers"`
}

// SignedPart is a presigned URL for one part.
type SignedPart struct {
	PartNumber int    `json:"partNumber"`
	UploadURL  string `json:"uploadUrl"`
	ExpiresAt  string `json:"expiresAt"`
}

// SignPartsResponse is returned by POST /v1/uploads/:id/parts.
type SignPartsResponse struct {
	Parts []SignedPart `json:"parts"`
}

// CompletedPart is a part that was stored, with its ETag.
type CompletedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

// CompleteUpload is the body of POST /v1/uploads/:id/complete.
type CompleteUpload struct {
	Parts       []CompletedPart `json:"parts"`
	ContentHash string          `json:"contentHash"`
}

// DownloadRequest is the body of POST /v1/downloads.
type DownloadRequest struct {
	DriveItemID string `json:"driveItemId"`
}

// DownloadResponse holds a short-lived URL for the file's bytes.
type DownloadResponse struct {
	DownloadURL string `json:"downloadUrl"`
	ExpiresAt   string `json:"expiresAt"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentHash string `json:"contentHash"`
}

// Version is one stored version of a file.
type Version struct {
	ID          string `json:"id"`
	ContentHash string `json:"contentHash"`
}

// VersionsResponse lists a file's versions.
type VersionsResponse struct {
	Items []Version `json:"items"`
}

// Storage is the account's storage use.
type Storage struct {
	QuotaBytes     int64 `json:"quotaBytes"`
	UsedBytes      int64 `json:"usedBytes"`
	ReservedBytes  int64 `json:"reservedBytes"`
	AvailableBytes int64 `json:"availableBytes"`
}

// User is the signed-in account.
type User struct {
	ID       string    `json:"id"`
	Email    string    `json:"email"`
	Username string    `json:"username"`
	E2EE     *UserE2EE `json:"e2ee"`
}

// UserE2EE is set while the account uses end-to-end encryption.
type UserE2EE struct {
	EnabledAt string `json:"enabledAt"`
	// DecryptingSince is set while encryption is being turned off: new names
	// and files go up unencrypted, and stored ones are still encrypted.
	DecryptingSince *string `json:"decryptingSince"`
}

// PassphraseEnvelope is the master key wrapped by a key derived from the
// passphrase with Argon2id.
type PassphraseEnvelope struct {
	KDF         string `json:"kdf"`
	Salt        string `json:"salt"`
	MemoryKiB   int    `json:"memoryKiB"`
	Iterations  int    `json:"iterations"`
	Parallelism int    `json:"parallelism"`
	IV          string `json:"iv"`
	Ciphertext  string `json:"ciphertext"`
}

// RecoveryEnvelope is the master key wrapped by a key derived from the
// recovery key with HKDF.
type RecoveryEnvelope struct {
	KDF        string `json:"kdf"`
	Salt       string `json:"salt"`
	IV         string `json:"iv"`
	Ciphertext string `json:"ciphertext"`
}

// E2EEProgress is how far encrypting (or decrypting) the stored files has got.
type E2EEProgress struct {
	Complete bool `json:"complete"`
}

// E2EEState is returned by GET /v1/e2ee.
type E2EEState struct {
	E2EE struct {
		Enabled         bool                `json:"enabled"`
		Passphrase      *PassphraseEnvelope `json:"passphrase"`
		Recovery        *RecoveryEnvelope   `json:"recovery"`
		Migration       *E2EEProgress       `json:"migration"`
		DecryptingSince *string             `json:"decryptingSince"`
	} `json:"e2ee"`
}

// MeResponse is returned by GET /v1/users/me.
type MeResponse struct {
	User    User    `json:"user"`
	Storage Storage `json:"storage"`
}

// EmptyTrash is the body of POST /v1/drive/trash/empty.
type EmptyTrash struct {
	OperationID string `json:"operationId"`
}

// Error is the body of every failed request.
type Error struct {
	Body struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"requestId"`
	} `json:"error"`
	StatusCode int `json:"-"`
}

// Error satisfies the error interface.
func (e *Error) Error() string {
	if e.Body.Code == "" {
		return fmt.Sprintf("harbor0: HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("harbor0: %s: %s (HTTP %d, request %s)", e.Body.Code, e.Body.Message, e.StatusCode, e.Body.RequestID)
}

// Error codes rclone acts on.
const (
	CodeNotFound         = "ITEM_NOT_FOUND"
	CodeParentNotFound   = "PARENT_NOT_FOUND"
	CodeNameConflict     = "NAME_CONFLICT"
	CodeRevisionConflict = "REVISION_CONFLICT"
	CodeConcurrent       = "CONCURRENT_UPDATE"
	CodeValidation       = "VALIDATION_ERROR"
	CodeQuotaExceeded    = "STORAGE_QUOTA_EXCEEDED"
	CodeBackupImmutable  = "BACKUP_IMMUTABLE"
	CodeRateLimited      = "RATE_LIMITED"
	CodeAuthInvalid      = "AUTH_INVALID"
	CodeTokenScope       = "TOKEN_SCOPE"
	CodeTokenNotAllowed  = "TOKEN_NOT_ALLOWED"
	CodeDeviceRevoked    = "DEVICE_REVOKED"
	CodeAccountSuspended = "ACCOUNT_SUSPENDED"
	CodeE2EERequired     = "E2EE_REQUIRED"
	CodeE2EEOff          = "E2EE_OFF"
	CodeE2EEUnsupported  = "E2EE_UNSUPPORTED"
)
