package dosya

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

// Request headers the upload endpoints read to set the modification and
// creation time of a file (Unix seconds); see lib/upload/source-timestamps.ts.
const (
	sourceMTimeHeader = "x-dosya-source-mtime"
	sourceCTimeHeader = "x-dosya-source-ctime"
)

// fileTimes are the times to store a file with, zero for one that isn't known
type fileTimes struct {
	modified, created time.Time
}

// headers returns the ExtraHeaders that carry the times on an upload. The
// server clamps implausible values itself, but a zero time is never worth a
// header.
func (t fileTimes) headers() map[string]string {
	headers := map[string]string{}
	if !t.modified.IsZero() {
		headers[sourceMTimeHeader] = strconv.FormatInt(t.modified.Unix(), 10)
	}
	if !t.created.IsZero() {
		headers[sourceCTimeHeader] = strconv.FormatInt(t.created.Unix(), 10)
	}
	return headers
}

// timesOf returns the times to store src with. Those from its metadata take
// precedence if --metadata is in use.
func (f *Fs) timesOf(ctx context.Context, src fs.ObjectInfo, options []fs.OpenOption) (times fileTimes, err error) {
	times.modified = src.ModTime(ctx)
	meta, err := fs.GetMetadataOptions(ctx, f, src, options)
	if err != nil {
		return times, fmt.Errorf("failed to read metadata from source object: %w", err)
	}
	for key, dst := range map[string]*time.Time{"mtime": &times.modified, "btime": &times.created} {
		if value, ok := meta[key]; ok {
			t, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				fs.Debugf(src, "Ignoring metadata %s: %v", key, err)
				continue
			}
			*dst = t
		}
	}
	return times, nil
}

// workspaceHintHeader names the workspace a by-id request is about. The API
// maps an id to its workspace through an index the workspace fills about a
// second after a write, so an id this client was handed moments ago can still
// miss; the hint lets the server look for it in the named workspace instead.
// It only locates: every route still checks membership against the workspace
// it resolved, and a workspace-pinned key's hint is ignored unless it matches.
const workspaceHintHeader = "X-Dosya-Workspace"

// byIDHeaders returns the ExtraHeaders every /api/files/:id and
// /api/folders/:id call carries, or nil when no workspace is configured.
func (f *Fs) byIDHeaders() map[string]string {
	if f.opt.WorkspaceID == "" {
		return nil
	}
	return map[string]string{workspaceHintHeader: f.opt.WorkspaceID}
}

// retryErrorCodes is a slice of error codes that we will retry
var retryErrorCodes = []int{
	429, // Too Many Requests
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
}

// shouldRetry returns a boolean as to whether this resp and err
// deserve to be retried
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	retry := fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes)
	if retry {
		if d, ok := retryAfter(resp); ok {
			// The API answers 503 + Retry-After while a workspace is being
			// moved between storage homes, and Cloudflare sends it with 429.
			// The pacer's own backoff tops out at maxSleep, far short of that.
			fs.Debugf(nil, "Server asked to retry after %v", d)
			err = pacer.RetryAfterError(err, d)
		}
	}
	return retry, err
}

// maxRetryAfter caps how long a single Retry-After is honoured for
const maxRetryAfter = 5 * time.Minute

// retryAfter reads a 429 or 503 response's Retry-After header, which the API
// sends as whole seconds
func retryAfter(resp *http.Response) (time.Duration, bool) {
	if resp == nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return 0, false
	}
	seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
	if err != nil || seconds <= 0 {
		return 0, false
	}
	return min(time.Duration(seconds)*time.Second, maxRetryAfter), true
}

// errorHandler decodes a non-2xx response into an *api.Error so callers can
// act on the machine-readable error_code rather than the message text.
func errorHandler(resp *http.Response) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		return fmt.Errorf("error reading error out of body: %w", err)
	}
	apiErr := &api.Error{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
	}
	if json.Unmarshal(body, apiErr) != nil || apiErr.Message == "" {
		// Not the API's JSON shape (e.g. an edge response that never
		// reached the API) - keep the body text so it isn't lost.
		apiErr.ErrorCode = ""
		apiErr.Message = strings.TrimSpace(string(body))
	}
	return apiErr
}

// hasStatus returns whether err is an answer from the API with one of the status
// codes
func hasStatus(err error, statusCodes ...int) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && slices.Contains(statusCodes, apiErr.StatusCode)
}

// encodeName returns the name to store leaf under. The server removes white
// space around names, of which the encoding only takes care of the space. It is
// an error if there is any other, as the file wouldn't be found again.
func (f *Fs) encodeName(leaf string) (string, error) {
	name := f.opt.Enc.FromStandardName(leaf)
	if trimName(name) != name {
		return "", fserrors.NoRetryError(fmt.Errorf("can't store %+q as the server removes this white space from the start and end of names", leaf))
	}
	return name, nil
}

// trimName does to a name what the server does
func trimName(name string) string {
	return strings.TrimFunc(name, func(r rune) bool {
		return r == 0xFEFF || (r != 0x85 && unicode.IsSpace(r))
	})
}

// The workspace caps the number of in-flight uploads per user. The API
// refuses an upload/init past that cap with a 400 carrying
// error_code "concurrent_upload_limit", and documents it as an error to
// wait on rather than give up on: slots free as uploads finish, and the
// server marks sessions idle for 10 minutes as failed, so waiting up to
// that long guarantees progress unless the workspace really is saturated.
// A 400 is deliberately outside the pacer's retry codes, so the wait
// lives in waitForUploadSlot instead of shouldRetry.
var (
	concurrentUploadRetryDelay = 100 * time.Millisecond // doubled each time
	concurrentUploadDelayMax   = 5 * time.Second
	concurrentUploadWaitMax    = 10 * time.Minute
)

// abortUploadTimeout bounds the abort of a session the client is giving up on,
// which runs outside the transfer's context so a cancelled transfer still
// sends it
const abortUploadTimeout = 10 * time.Second

// isConcurrentUploadLimit reports whether err is the API refusing an
// upload because the workspace's concurrent upload limit is reached
func isConcurrentUploadLimit(err error) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.ErrorCode == "concurrent_upload_limit"
}

// listPageSize is the largest page GET /api/files will serve
const listPageSize = 500

// listFilesAndFolders lists files and folders in a directory, or those in the
// trash of the workspace if deleted is set
//
// The API pages files (at most listPageSize per page) but returns every
// folder on each page, so the files from all pages are gathered and the
// folders are taken from the first page only.
//
// Each page starts at the cursor that came with the one before, as a file could
// be missed by going by page numbers if another is removed meanwhile. The trash
// only has those though.
func (f *Fs) listFilesAndFolders(ctx context.Context, folderID string, deleted bool) (*api.ListResponse, error) {
	var listing *api.ListResponse
	cursor := ""
	for page := 1; ; page++ {
		opts := rest.Opts{
			Method: "GET",
			Path:   "/api/files",
			Parameters: map[string][]string{
				"workspace_id": {f.opt.WorkspaceID},
				"per_page":     {strconv.Itoa(listPageSize)},
				"page":         {strconv.Itoa(page)},
				"cursor":       {cursor},
				"sort":         {"name"},
				"dir":          {"asc"},
			},
		}
		if folderID != "" && folderID != rootID {
			opts.Parameters["folder_id"] = []string{folderID}
		}
		if deleted {
			opts.Parameters["deleted"] = []string{"1"}
		}

		var result api.ListResponse
		err := f.pacer.Call(func() (bool, error) {
			result = api.ListResponse{}
			resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
			return shouldRetry(ctx, resp, err)
		})
		if err != nil {
			return nil, fmt.Errorf("couldn't list files: %w", err)
		}
		if !result.OK {
			return nil, fmt.Errorf("API error: %s", result.Error)
		}
		if listing == nil {
			listing = &result
		} else {
			listing.Files = append(listing.Files, result.Files...)
		}
		next := result.Pagination.NextCursor
		if next == "" && (cursor != "" || page >= result.Pagination.TotalPages) {
			return listing, nil
		}
		cursor = next
	}
}

// createFolder creates a folder
func (f *Fs) createFolder(ctx context.Context, name string, parentID string) (*api.CreateFolderResponse, error) {
	request := api.CreateFolderRequest{
		WorkspaceID: f.opt.WorkspaceID,
		Name:        name,
	}
	if parentID != "" && parentID != rootID {
		request.ParentID = &parentID
	}

	opts := rest.Opts{
		Method: "POST",
		Path:   "/api/folders",
	}

	var result api.CreateFolderResponse
	err := f.pacer.Call(func() (bool, error) {
		result = api.CreateFolderResponse{}
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't create folder: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// removeFolder deletes a folder
//
// ?permanent=1 trashes and purges a live folder in one request on today's
// API. ifEmpty also sends ?if_empty=1, which asks the server to refuse with
// HTTP 409 "Folder is not empty" instead of purging a folder that still
// holds a live file or a live child folder; that 409 is turned into
// fs.ErrorDirectoryNotEmpty here rather than treated as a generic API
// error, and it is never retried (409 is not one of retryErrorCodes). A big
// subtree is purged in bounded passes (202, complete=false), so keep
// calling until the purge is complete. An older server that ignores
// permanent=1 only trashes on the first call (answering permanent=false),
// so the loop's second pass sends the plain DELETE that purges it.
func (f *Fs) removeFolder(ctx context.Context, folderID string, ifEmpty bool) error {
	parameters := map[string][]string{"permanent": {"1"}}
	if ifEmpty {
		parameters["if_empty"] = []string{"1"}
	}
	opts := rest.Opts{
		Method:       "DELETE",
		Path:         "/api/folders/" + folderID,
		Parameters:   parameters,
		ExtraHeaders: f.byIDHeaders(),
	}

	tries := 0
	for pass := 0; ; pass++ {
		var result api.DeleteFolderResponse
		var statusCode int
		err := f.pacer.Call(func() (bool, error) {
			resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
			if resp != nil {
				statusCode = resp.StatusCode
			}
			tries++
			return shouldRetry(ctx, resp, err)
		})
		if tries > 1 && statusCode == http.StatusNotFound {
			return nil // an earlier try did it and only the answer was lost
		}
		if err != nil {
			if ifEmpty && statusCode == http.StatusConflict {
				return fs.ErrorDirectoryNotEmpty
			}
			if pass == 0 {
				return fmt.Errorf("couldn't remove folder: %w", err)
			}
			return fmt.Errorf("couldn't permanently remove folder: %w", err)
		}
		if !result.OK {
			return fmt.Errorf("API error: %s", result.Error)
		}
		if result.Permanent && result.Complete {
			return nil
		}
		if pass >= maxFolderPurgePasses {
			return fmt.Errorf("couldn't permanently remove folder: purge still incomplete after %d passes", pass)
		}
	}
}

// maxFolderPurgePasses bounds the DELETE calls spent purging one folder
const maxFolderPurgePasses = 1000

// moveFolder moves a folder to a new parent and, if newName is non-empty,
// renames it in the same request
func (f *Fs) moveFolder(ctx context.Context, folderID string, newParentID string, newName string) error {
	request := api.MoveFolderRequest{Name: newName}
	if newParentID != "" && newParentID != rootID {
		request.ParentID = &newParentID
	}
	opts := rest.Opts{
		Method:       "PUT",
		Path:         "/api/folders/" + folderID + "/move",
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.Response
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if isSamePlace(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("couldn't move folder: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("API error: %s", result.Error)
	}
	return nil
}

// isSamePlace returns whether err is that what was to be moved is there
// already, which is what an earlier try did if only the answer to it was lost
func isSamePlace(err error) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.ErrorCode == "same_place"
}

// deleteFile deletes a file
//
// ?permanent=1 trashes and purges it in one request on today's API. An
// older server that ignores the flag only soft-deletes it, answering
// permanent=false, so a second DELETE on the now soft-deleted file purges
// it from the database and R2, as it always has.
func (f *Fs) deleteFile(ctx context.Context, fileID string) error {
	opts := rest.Opts{
		Method:       "DELETE",
		Path:         "/api/files/" + fileID,
		Parameters:   map[string][]string{"permanent": {"1"}},
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.DeleteFileResponse
	tries := 0
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		tries++
		return shouldRetry(ctx, resp, err)
	})
	if tries > 1 && hasStatus(err, http.StatusNotFound) {
		return nil // an earlier try did it and only the answer was lost
	}
	if err != nil {
		return fmt.Errorf("couldn't delete file: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("API error: %s", result.Error)
	}

	// Answered into its own value so a field the second response omits
	// can't be read off the first.
	if !result.Permanent {
		var permanent api.DeleteFileResponse
		err = f.pacer.Call(func() (bool, error) {
			resp, err := f.rest.CallJSON(ctx, &opts, nil, &permanent)
			return shouldRetry(ctx, resp, err)
		})
		if err != nil {
			return fmt.Errorf("couldn't permanently delete file: %w", err)
		}
		if !permanent.OK {
			return fmt.Errorf("API error: %s", permanent.Error)
		}
	}
	return nil
}

// setModified sets the modification time of a file. It returns
// fs.ErrorCantSetModTime if only uploading the file again may do that: the
// server is too old, or doesn't take that time or a change of this file.
func (f *Fs) setModified(ctx context.Context, fileID string, modTime time.Time) error {
	request := api.SetModifiedRequest{ModifiedAt: modTime.Unix()}
	opts := rest.Opts{
		Method:       "PUT",
		Path:         "/api/files/" + fileID + "/modified",
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.Response
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if hasStatus(err, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound) {
		fs.Debugf(f, "Couldn't set modification time: %v", err)
		return fs.ErrorCantSetModTime
	}
	if err != nil {
		return fmt.Errorf("couldn't set modification time: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("API error: %s", result.Error)
	}
	return nil
}

// moveFile moves a file to a new folder and, if newName is non-empty,
// renames it in the same request
func (f *Fs) moveFile(ctx context.Context, fileID string, folderID string, newName string) error {
	request := api.MoveFileRequest{}
	if folderID != "" && folderID != rootID {
		request.FolderID = &folderID
	}
	if newName != "" {
		request.Name = &newName
	}
	opts := rest.Opts{
		Method:       "PUT",
		Path:         "/api/files/" + fileID + "/move",
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.Response
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if isSamePlace(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("couldn't move file: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("API error: %s", result.Error)
	}
	return nil
}

// copyFile copies a file to a folder
func (f *Fs) copyFile(ctx context.Context, fileID string, folderID string, name string) (*api.CopyFileResponse, error) {
	request := api.CopyFileRequest{Name: name}
	if folderID != "" && folderID != rootID {
		request.FolderID = &folderID
	}
	opts := rest.Opts{
		Method:       "POST",
		Path:         "/api/files/" + fileID + "/copy",
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.CopyFileResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't copy file: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// downloadURL returns a signed storage URL for a file
//
// NoRedirect stops the client following the 302 with the API's
// Authorization header attached. A 302 is not a 2xx, so Call reports it
// as an error (having read and closed the body); the Location header
// is what actually matters, and finding it clears the error, as in
// backend/linkbox.
func (f *Fs) downloadURL(ctx context.Context, fileID string) (*link, error) {
	opts := rest.Opts{
		Method:       "GET",
		Path:         "/api/files/" + fileID + "/download",
		ExtraHeaders: f.byIDHeaders(),
		NoRedirect:   true,
	}
	var l *link
	err := f.pacer.Call(func() (bool, error) {
		asked := time.Now()
		resp, err := f.rest.Call(ctx, &opts)
		if resp != nil {
			if location := resp.Header.Get("Location"); location != "" {
				l, err = newLink(location, asked), nil
			} else if resp.StatusCode == http.StatusTooManyRequests {
				// Files that are open come first when more are allowed
				d, _ := retryAfter(resp)
				f.ahead.mu.Lock()
				f.ahead.wait(d + signPause)
				f.ahead.mu.Unlock()
			}
		}
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't get download URL: %w", err)
	}
	if l == nil {
		return nil, errors.New("no download URL in redirect response")
	}
	return l, nil
}

const (
	downloadURLsPath     = "/api/files/download-urls"
	downloadMarkerHeader = "X-Dosya-Download" // set on every answer from the route
	downloadURLsMax      = 100                // most files it takes
)

// downloadURLs returns signed storage URLs by file ID, leaving out files that
// can't be downloaded
func (f *Fs) downloadURLs(ctx context.Context, fileIDs []string) (map[string]*link, error) {
	request := api.DownloadURLsRequest{FileIDs: fileIDs}
	opts := rest.Opts{
		Method:       "POST",
		Path:         downloadURLsPath,
		ExtraHeaders: f.byIDHeaders(),
	}
	var result api.DownloadURLsResponse
	var resp *http.Response
	var asked time.Time
	err := f.ahead.pacer.Call(func() (bool, error) {
		var err error
		asked = time.Now()
		resp, err = f.rest.CallJSON(ctx, &opts, &request, &result)
		if hasStatus(err, http.StatusTooManyRequests) {
			return false, err // asking for one at a time may work
		}
		return shouldRetry(ctx, resp, err)
	})
	if resp != nil && resp.StatusCode == http.StatusNotFound && resp.Header.Get(downloadMarkerHeader) != "" {
		return nil, nil // none of the files
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't get download URLs: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	links := make(map[string]*link, len(result.Files))
	for _, file := range result.Files {
		if file.URL != "" {
			links[file.ID] = newLink(file.URL, asked)
		}
	}
	return links, nil
}

// totalParts returns the parameters to tell the server the number of parts of
// a file of unknown size, or none if that is 0
func totalParts(total int) url.Values {
	if total == 0 {
		return nil
	}
	return url.Values{"total_parts": {strconv.Itoa(total)}}
}

// uploadPart uploads in as one part of a multipart upload. total is the number
// of parts if the server doesn't know it yet and this is the last one.
func (f *Fs) uploadPart(ctx context.Context, in io.ReadSeeker, size int64, sessionID string, partNumber, total int) error {
	hasher := md5.New()
	var hashed *readers.CountingReader
	opts := rest.Opts{
		Method:        "PUT",
		Path:          "/api/upload/" + sessionID + "/part/" + strconv.Itoa(partNumber),
		Parameters:    totalParts(total),
		ContentLength: &size,
		ContentType:   "application/octet-stream",
	}

	var result api.UploadPartResponse
	err := f.pacer.Call(func() (bool, error) {
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		hasher.Reset()
		hashed = readers.NewCountingReader(io.TeeReader(in, hasher))
		// With a Close method the call waits until in is no longer in use
		opts.Body = io.NopCloser(hashed)
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return fmt.Errorf("couldn't upload part %d: %w", partNumber, err)
	}
	if !result.OK {
		return fmt.Errorf("API error: %s", result.Error)
	}
	if len(result.ETag) != 2*md5.Size {
		return nil
	}
	if hashed.BytesRead() != uint64(size) {
		// The server had the part from an earlier try and didn't read it
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return err
		}
		hasher.Reset()
		if _, err := io.Copy(hasher, in); err != nil {
			return err
		}
	}
	if sum := hex.EncodeToString(hasher.Sum(nil)); sum != result.ETag {
		return fmt.Errorf("part %d corrupted on transfer: MD5 differs, sent %q but server has %q", partNumber, sum, result.ETag)
	}
	return nil
}

// completeUpload finalizes a multipart upload. total is the number of parts if
// the server may not know it yet.
func (f *Fs) completeUpload(ctx context.Context, sessionID string, total int, times fileTimes) (*api.UploadCompleteResponse, error) {
	opts := rest.Opts{
		Method:       "POST",
		Path:         "/api/upload/" + sessionID + "/complete",
		Parameters:   totalParts(total),
		ExtraHeaders: times.headers(),
	}

	var result api.UploadCompleteResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't complete upload: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// waitForUploadSlot runs call, and when the API refuses it because every
// upload slot is taken, waits and runs it again until it is accepted or
// concurrentUploadWaitMax has passed with no other upload from here to wait
// for. Any other error is returned as is.
func (f *Fs) waitForUploadSlot(ctx context.Context, fileName string, call func() error) error {
	deadline := time.Now().Add(concurrentUploadWaitMax)
	for delay := concurrentUploadRetryDelay; ; delay = min(2*delay, concurrentUploadDelayMax) {
		err := call()
		if err == nil {
			return nil
		}
		if !isConcurrentUploadLimit(err) || (time.Now().After(deadline) && len(f.parts) == 0) {
			return err
		}
		fs.Debugf(f, "Upload slots in use, waiting %v before retrying %q: %v", delay, fileName, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// initUpload initializes a new upload session in parts. size is -1 if it isn't
// known.
func (f *Fs) initUpload(ctx context.Context, size int64, mimeType string, to target) (*api.UploadInitResponse, error) {
	name, err := to.name()
	if err != nil {
		return nil, err
	}
	request := api.UploadInitRequest{
		WorkspaceID:    f.opt.WorkspaceID,
		FileName:       name,
		FileSize:       max(size, 0),
		MimeType:       mimeType,
		FileID:         to.fileID,
		ForceMultipart: true,
		SizeUnknown:    size < 0,
	}
	if to.dirID != rootID {
		request.FolderID = &to.dirID
	}

	opts := rest.Opts{
		Method: "POST",
		Path:   "/api/upload/init",
	}

	var result api.UploadInitResponse
	err = f.waitForUploadSlot(ctx, name, func() error {
		result = api.UploadInitResponse{}
		return f.pacer.Call(func() (bool, error) {
			resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
			return shouldRetry(ctx, resp, err)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't init upload: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

const (
	oneShotPath         = "/api/upload/file"
	clientSHA256Header  = "x-dosya-sha256"
	oneShotServerMax    = 50 * 1024 * 1024 // most bytes it takes
	defaultUploadCutoff = fs.SizeSuffix(oneShotServerMax)

	// How much of a file of unknown size is read to see whether one request is
	// enough for it
	streamStart = 10 * fs.Mebi
)

// uploadCutoff is the configured cutoff, clamped to what the server takes and
// to what there is memory for
func (f *Fs) uploadCutoff(ctx context.Context) int64 {
	cutoff := min(int64(f.opt.UploadCutoff), oneShotServerMax)
	if memory := int64(fs.GetConfig(ctx).MaxBufferMemory); memory > 0 {
		cutoff = min(cutoff, memory/2)
	}
	return cutoff
}

// uploadOneShot uploads the size bytes of in as a whole file in one request.
//
// They are held in memory, so that a retry can send all of them again, and
// their SHA-256 goes along so the server checks the bytes it stored against
// the ones that were sent.
func (f *Fs) uploadOneShot(ctx context.Context, in io.Reader, size int64, mimeType string, to target) (_ *api.UploadCompleteResponse, err error) {
	name, err := to.name()
	if err != nil {
		return nil, err
	}
	// One byte more as it takes another page to find the end of the last one
	rw := multipart.NewRW().Reserve(size + 1)
	defer fs.CheckClose(rw, &err)
	in, wrap := accounting.UnWrap(in) // to account for it when it is sent
	hasher := sha256.New()
	n, err := io.CopyN(rw, io.TeeReader(in, hasher), size)
	if err == io.EOF {
		return nil, fmt.Errorf("expected %d bytes in input, but got %d: %w", size, n, io.ErrUnexpectedEOF)
	} else if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	headers := to.times.headers()
	headers[clientSHA256Header] = hex.EncodeToString(hasher.Sum(nil))
	params := url.Values{}
	params.Set("workspace_id", f.opt.WorkspaceID)
	params.Set("file_name", name)
	if mimeType != "" {
		params.Set("mime_type", mimeType)
	}
	if to.dirID != rootID {
		params.Set("folder_id", to.dirID)
	}
	if to.fileID != nil {
		params.Set("file_id", *to.fileID)
	}
	opts := rest.Opts{
		Method:        "PUT",
		Path:          oneShotPath,
		Parameters:    params,
		ContentLength: &size,
		ContentType:   "application/octet-stream",
		ExtraHeaders:  headers,
	}

	var result api.UploadCompleteResponse
	err = f.waitForUploadSlot(ctx, name, func() error {
		return f.pacer.Call(func() (bool, error) {
			if _, err := rw.Seek(0, io.SeekStart); err != nil {
				return false, err
			}
			// With a Close method the call waits until rw is no longer in use
			opts.Body = io.NopCloser(wrap(rw))
			result = api.UploadCompleteResponse{}
			resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
			return shouldRetry(ctx, resp, err)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't upload file: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// abortUpload retires an upload session the client is giving up on.
//
// Best effort: the server reclaims an abandoned session itself, so a failure
// here - including an older server with no such route - costs the slot the
// wait it would have cost anyway and is not worth failing an upload over.
// Sent on a context of its own so a cancelled transfer still gives its slot
// back rather than leaving it to the sweep.
func (f *Fs) abortUpload(ctx context.Context, sessionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortUploadTimeout)
	defer cancel()
	opts := rest.Opts{
		Method:     "DELETE",
		Path:       "/api/upload/" + sessionID,
		NoResponse: true,
	}
	err := f.pacer.CallNoRetry(func() (bool, error) {
		resp, err := f.rest.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		fs.Debugf(f, "Couldn't abort upload session %q: %v", sessionID, err)
	}
}

// createShareLink creates a public share link for a file
func (f *Fs) createShareLink(ctx context.Context, fileID string, expire fs.Duration) (*api.ShareLinkResponse, error) {
	request := api.ShareLinkRequest{}
	if expire < fs.DurationOff {
		days := int(time.Duration(expire).Hours() / 24)
		if days < 1 {
			days = 1
		}
		request.ExpiresInDays = &days
	}

	opts := rest.Opts{
		Method:       "POST",
		Path:         "/api/files/" + fileID + "/share",
		ExtraHeaders: f.byIDHeaders(),
	}

	var result api.ShareLinkResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't create share link: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// getWorkspaceInfo fetches workspace storage info
// listWorkspaces lists the workspaces this credential can reach. An API key
// pinned to a workspace sees exactly one: its own.
func (f *Fs) listWorkspaces(ctx context.Context) ([]api.Workspace, error) {
	opts := rest.Opts{
		Method: "GET",
		Path:   "/api/workspaces",
	}

	var result api.WorkspaceListResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't list workspaces: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return result.Workspaces, nil
}

func (f *Fs) getWorkspaceInfo(ctx context.Context) (*api.WorkspaceInfoResponse, error) {
	opts := rest.Opts{
		Method: "GET",
		Path:   "/api/workspaces/" + f.opt.WorkspaceID,
	}

	var result api.WorkspaceInfoResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't get workspace info: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}
