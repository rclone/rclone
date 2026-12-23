// Package api has type definitions for dosya.dev
package api

import "fmt"

// Response is the base response wrapper
type Response struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Error is an error response from the API.
//
// StatusCode and Status are filled in from the HTTP response. The API
// sets ErrorCode on the errors a client is expected to act on rather
// than just report, e.g. "concurrent_upload_limit".
type Error struct {
	StatusCode           int    `json:"-"`
	Status               string `json:"-"`
	OK                   bool   `json:"ok"`
	Message              string `json:"error"`
	ErrorCode            string `json:"error_code,omitempty"`
	MaxConcurrentUploads int    `json:"max_concurrent_uploads,omitempty"`
	// ID and name of the folders that were found of a path that wasn't
	Chain [][2]string `json:"chain,omitempty"`
}

// Error satisfies the error interface
func (e *Error) Error() string {
	out := fmt.Sprintf("HTTP error %d (%s)", e.StatusCode, e.Status)
	if e.Message != "" {
		out += ": " + e.Message
	}
	if e.ErrorCode != "" {
		out += " (" + e.ErrorCode + ")"
	}
	return out
}

// FileItem represents a file from the dosya API
type FileItem struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	SizeBytes int64   `json:"size_bytes"`
	MimeType  string  `json:"mime_type"`
	Extension string  `json:"extension"`
	Region    string  `json:"region"`
	CreatedAt float64 `json:"created_at"`
	UpdatedAt float64 `json:"updated_at"`
	FolderID  *string `json:"folder_id"`
	IsSynced  int     `json:"is_synced"`
	// ContentHash is the lowercase-hex SHA-256 of the file's bytes, or "" while
	// the server hasn't computed it, which takes a moment for a file uploaded
	// in parts.
	ContentHash string `json:"content_hash"`
}

// FolderItem represents a folder from the dosya API
type FolderItem struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	ParentID  *string `json:"parent_id"`
	CreatedAt float64 `json:"created_at"`
	FileCount int     `json:"file_count"`
	IsSynced  int     `json:"is_synced"`
}

// SetModifiedRequest is the request body for PUT /api/files/:id/modified
type SetModifiedRequest struct {
	ModifiedAt int64 `json:"modified_at"`
}

// ListResponse is the response from GET /api/files
type ListResponse struct {
	Response
	Files      []FileItem   `json:"files"`
	Folders    []FolderItem `json:"folders"`
	Pagination Pagination   `json:"pagination"`
}

// Pagination describes which page of files a ListResponse holds
type Pagination struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	TotalFiles int `json:"total_files"`
	TotalPages int `json:"total_pages"`
	// Where the next page starts, empty for the last one
	NextCursor string `json:"next_cursor"`
}

// CreateFolderRequest is the request body for POST /api/folders
type CreateFolderRequest struct {
	WorkspaceID string  `json:"workspace_id"`
	ParentID    *string `json:"parent_id"`
	Name        string  `json:"name"`
}

// CreateFolderResponse is the response from POST /api/folders
type CreateFolderResponse struct {
	Response
	Folder struct {
		ID        string  `json:"id"`
		Name      string  `json:"name"`
		ParentID  *string `json:"parent_id"`
		Workspace string  `json:"workspace_id"`
	} `json:"folder"`
	// The folders that had to be made for a name with more than one in it
	CreatedFolders []FolderItem `json:"created_folders"`
}

// DeleteFolderResponse is the response from DELETE /api/folders/:id
type DeleteFolderResponse struct {
	Response
	Permanent      bool `json:"permanent"`
	Complete       bool `json:"complete"`
	Remaining      int  `json:"remaining"`
	FilesAffected  int  `json:"files_affected"`
	FoldersRemoved int  `json:"folders_removed"`
}

// MoveFolderRequest is the request body for PUT /api/folders/:id/move
type MoveFolderRequest struct {
	ParentID *string `json:"parent_id"`
	Name     string  `json:"name,omitempty"`
}

// UploadInitRequest is the request body for POST /api/upload/init
type UploadInitRequest struct {
	WorkspaceID string  `json:"workspace_id"`
	FileName    string  `json:"file_name"`
	FileSize    int64   `json:"file_size"`
	MimeType    string  `json:"mime_type"`
	Region      string  `json:"region,omitempty"`
	FolderID    *string `json:"folder_id"`
	FileID      *string `json:"file_id,omitempty"`
	// Upload in parts even if the file is small
	ForceMultipart bool `json:"force_multipart,omitempty"`
	// FileSize isn't known, so the number of parts will be told later
	SizeUnknown bool `json:"size_unknown,omitempty"`
}

// UploadInitResponse is the response from POST /api/upload/init
type UploadInitResponse struct {
	Response
	SessionID   string `json:"session_id"`
	UploadURL   string `json:"upload_url"`
	WorkspaceID string `json:"workspace_id"`
	FileName    string `json:"file_name"`
	FileSize    int64  `json:"file_size"`
	MimeType    string `json:"mime_type"`
	Extension   string `json:"extension"`
	Region      string `json:"region"`
	Resumable   *struct {
		PartSize      int64  `json:"part_size"`
		TotalParts    int    `json:"total_parts"` // 0 if the size is unknown
		PartUploadURL string `json:"part_upload_url"`
		CompleteURL   string `json:"complete_url"`
		StatusURL     string `json:"status_url"`
		// Set if the first part needn't be there before the others are sent
		ParallelParts bool `json:"parallel_parts"`
	} `json:"resumable"`
}

// UploadCompleteResponse is the response from PUT /api/upload/:sessionId or POST /api/upload/:sessionId/complete
type UploadCompleteResponse struct {
	Response
	File struct {
		ID        string  `json:"id"`
		Name      string  `json:"name"`
		SizeBytes int64   `json:"size_bytes"`
		MimeType  string  `json:"mime_type"`
		Extension string  `json:"extension"`
		Region    string  `json:"region"`
		Version   int     `json:"version"`
		CreatedAt float64 `json:"created_at"`
		// SHA-256 of the uploaded bytes for a single-shot (small-file) upload;
		// "" for a multipart upload, which the server hashes after this.
		ContentHash string `json:"content_hash"`
	} `json:"file"`
}

// UploadPartResponse is the response from PUT /api/upload/:sessionId/part/:partNumber
type UploadPartResponse struct {
	Response
	PartNumber     int    `json:"part_number"`
	ETag           string `json:"etag"`
	BytesUploaded  int64  `json:"bytes_uploaded"`
	PartsCompleted int    `json:"parts_completed"`
	TotalParts     int    `json:"total_parts"`
}

// DeleteFileResponse is the response from DELETE /api/files/:id
type DeleteFileResponse struct {
	Response
	Permanent bool `json:"permanent"`
}

// MoveFileRequest is the request body for PUT /api/files/:id/move
type MoveFileRequest struct {
	FolderID *string `json:"folder_id"`
	Name     *string `json:"name,omitempty"`
}

// CopyFileRequest is the request body for POST /api/files/:id/copy
type CopyFileRequest struct {
	FolderID *string `json:"folder_id"`
	Name     string  `json:"name,omitempty"`
}

// CopyFileResponse is the response from POST /api/files/:id/copy
type CopyFileResponse struct {
	Response
	FileID string `json:"file_id"`
	Name   string `json:"name"`
}

// ShareLinkRequest is the request body for POST /api/files/:id/share
type ShareLinkRequest struct {
	ExpiresInDays *int `json:"expires_in_days,omitempty"`
}

// ShareLinkResponse is the response from POST /api/files/:id/share
type ShareLinkResponse struct {
	Response
	Link struct {
		ID        string  `json:"id"`
		Token     string  `json:"token"`
		URL       string  `json:"url"`
		ExpiresAt *int64  `json:"expires_at"`
		CreatedAt float64 `json:"created_at"`
	} `json:"link"`
}

// Workspace is one entry of the workspace list
type Workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WorkspaceListResponse is the response from GET /api/workspaces
type WorkspaceListResponse struct {
	Response
	Workspaces []Workspace `json:"workspaces"`
}

// WorkspaceInfoResponse is the response from GET /api/workspaces/:id
type WorkspaceInfoResponse struct {
	Response
	Storage struct {
		Used  int64 `json:"used"`
		Total int64 `json:"total"`
		Free  int64 `json:"free"`
	} `json:"storage"`
}

// DownloadURLsRequest is the body of POST /api/files/download-urls
type DownloadURLsRequest struct {
	FileIDs []string `json:"file_ids"`
}

// DownloadURLsResponse is the response from POST /api/files/download-urls:
// one signed storage URL per file the caller may download, and the ids of
// those it may not (or that do not exist) in Missing.
type DownloadURLsResponse struct {
	Response
	Files []struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		Name      string `json:"name"`
		SizeBytes int64  `json:"size_bytes"`
		ExpiresIn int    `json:"expires_in"`
	} `json:"files"`
	Missing []string `json:"missing"`
}

// TreeResponse is the response from GET /api/sync/tree: what is at a path
// and, to the depth asked for, below it.
//
// Folders and files come as columns. The first folder is the one at the path
// and the others follow the folder they are in. The files are in the order of
// the folders they are in, by name.
type TreeResponse struct {
	Response
	Kind string `json:"kind"` // "folder", or "file" for a path to one
	// False if there was too much to list all that was asked for
	Complete bool `json:"complete"`
	// ID and name of every folder on the way, with the one at the path
	Chain   [][2]string `json:"chain"`
	Folders struct {
		ID     []string `json:"id"`     // null for the root of the workspace
		Parent []int    `json:"parent"` // which of these it is in, -1 for the first
		Name   []string `json:"name"`
		MTime  []int64  `json:"mtime"`
		Closed []int    `json:"closed"` // 1 if it is locked, so not listed
	} `json:"folders"`
	Files struct {
		// How many files are in each folder. Folders after the end of
		// this haven't been listed.
		N     []int    `json:"n"`
		ID    []string `json:"id"`
		Name  []string `json:"name"`
		Size  []int64  `json:"size"`
		MTime []int64  `json:"mtime"`
		Mime  []int    `json:"mime"` // index into Mimes or -1
		Hash  []string `json:"hash"`
		// Only if asked for
		Created []int64 `json:"created,omitempty"`
	} `json:"files"`
	Mimes []string `json:"mimes"`
}
