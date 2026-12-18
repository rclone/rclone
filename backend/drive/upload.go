// Upload for drive
//
// Docs
// Resumable upload: https://developers.google.com/drive/web/manage-uploads#resumable
// Best practices: https://developers.google.com/drive/web/manage-uploads#best-practices
// Files insert: https://developers.google.com/drive/v2/reference/files/insert
// Files update: https://developers.google.com/drive/v2/reference/files/update
//
// This contains code adapted from google.golang.org/api (C) the GO AUTHORS

package drive

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/readers"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

const (
	// statusResumeIncomplete is the code returned by the Google uploader when the transfer is not yet complete.
	statusResumeIncomplete = 308
)

// resumableUpload is used by the generated APIs to provide resumable uploads.
// It is not used by developers directly.
type resumableUpload struct {
	f      *Fs
	remote string
	// URI is the resumable resource destination provided by the server after specifying "&uploadType=resumable".
	URI string
	// Media is the object being uploaded.
	Media io.Reader
	// MediaType defines the media type, e.g. "image/jpeg".
	MediaType string
	// ContentLength is the full size of the object being uploaded.
	ContentLength int64
	// Return value
	ret *drive.File
	// committed is the byte count the server reported in its last
	// 308 response, or -1 if it sent no Range header.
	committed int64
}

// Upload the io.Reader in of size bytes with contentType and info
func (f *Fs) Upload(ctx context.Context, in io.Reader, size int64, contentType, fileID, remote string, info *drive.File) (*drive.File, error) {
	params := url.Values{
		"alt":        {"json"},
		"uploadType": {"resumable"},
		"fields":     {partialFields},
	}
	params.Set("supportsAllDrives", "true")
	if f.opt.KeepRevisionForever {
		params.Set("keepRevisionForever", "true")
	}
	urls := "https://www.googleapis.com/upload/drive/v3/files"
	method := "POST"
	if fileID != "" {
		params.Set("setModifiedDate", "true")
		urls += "/{fileId}"
		method = "PATCH"
	}
	urls += "?" + params.Encode()
	var res *http.Response
	var err error
	err = f.pacer.Call(func() (bool, error) {
		var body io.Reader
		body, err = googleapi.WithoutDataWrapper.JSONReader(info)
		if err != nil {
			return false, err
		}
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, method, urls, body)
		if err != nil {
			return false, err
		}
		googleapi.Expand(req.URL, map[string]string{
			"fileId": fileID,
		})
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		req.Header.Set("X-Upload-Content-Type", contentType)
		if size >= 0 {
			req.Header.Set("X-Upload-Content-Length", fmt.Sprintf("%v", size))
		}
		res, err = f.client.Do(req)
		if err == nil {
			defer googleapi.CloseBody(res)
			err = googleapi.CheckResponse(res)
		}
		return f.shouldRetry(ctx, err)
	})
	if err != nil {
		return nil, err
	}
	loc := res.Header.Get("Location")
	rx := &resumableUpload{
		f:             f,
		remote:        remote,
		URI:           loc,
		Media:         in,
		MediaType:     contentType,
		ContentLength: size,
	}
	return rx.Upload(ctx)
}

// Make an http.Request for the range passed in
//
// The body is wrapped in readers.NoCloser so the transport can't upgrade it
// to an io.Closer and close it after each attempt — the chunk buffer is
// pool-backed, so an early close would free its pages and a retry would then
// read a dead buffer. The upload loop owns the buffer's lifetime.
func (rx *resumableUpload) makeRequest(ctx context.Context, start int64, body io.ReadSeeker, reqSize int64) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, "POST", rx.URI, readers.NoCloser(body))
	req.ContentLength = reqSize
	totalSize := "*"
	if rx.ContentLength >= 0 {
		totalSize = strconv.FormatInt(rx.ContentLength, 10)
	}
	if reqSize != 0 {
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %v-%v/%v", start, start+reqSize-1, totalSize))
	} else {
		req.Header.Set("Content-Range", fmt.Sprintf("bytes */%v", totalSize))
	}
	req.Header.Set("Content-Type", rx.MediaType)
	return req
}

// Transfer a chunk - caller must call googleapi.CloseBody(res) if err == nil || res != nil
func (rx *resumableUpload) transferChunk(ctx context.Context, start int64, chunk io.ReadSeeker, chunkSize int64) (int, error) {
	_, _ = chunk.Seek(0, io.SeekStart)
	req := rx.makeRequest(ctx, start, chunk, chunkSize)
	res, err := rx.f.client.Do(req)
	if err != nil {
		return 599, err
	}
	defer googleapi.CloseBody(res)
	if res.StatusCode == statusResumeIncomplete {
		committed, err := parseCommitted(res.Header.Get("Range"))
		if err != nil {
			// Not statusResumeIncomplete: the pacer closures in Upload
			// nil the error for 308/200/201, which would silently treat
			// an unparseable Range as "everything committed" — the same
			// corruption applying a missing Range here is meant to fix,
			// via a garbled header instead. 598 matches the decode-error
			// path below.
			return 598, err
		}
		rx.committed = committed
		return res.StatusCode, nil
	}
	err = googleapi.CheckResponse(res)
	if err != nil {
		return res.StatusCode, err
	}

	// When the entire file upload is complete, the server
	// responds with an HTTP 201 Created along with any metadata
	// associated with this resource. If this request had been
	// updating an existing entity rather than creating a new one,
	// the HTTP response code for a completed upload would have
	// been 200 OK.
	//
	// So parse the response out of the body.  We aren't expecting
	// any other 2xx codes, so we parse it unconditionally on
	// StatusCode
	if err = json.NewDecoder(res.Body).Decode(&rx.ret); err != nil {
		return 598, err
	}

	return res.StatusCode, nil
}

// Upload uploads the chunks from the input
// It retries each chunk using the pacer and --low-level-retries
func (rx *resumableUpload) Upload(ctx context.Context) (*drive.File, error) {
	start := int64(0)
	var StatusCode int
	var err error
	chunkSize := int64(rx.f.opt.ChunkSize)
	for finished := false; !finished; {
		reqSize := chunkSize
		if rx.ContentLength >= 0 {
			if start >= rx.ContentLength {
				break
			}
			reqSize = min(rx.ContentLength-start, chunkSize)
		}

		// Buffer the chunk in memory from the global pool so reads are
		// repeatable for retries
		rw := multipart.NewRW()
		var n int64
		n, err = io.CopyN(rw, rx.Media, reqSize)
		if rx.ContentLength < 0 {
			if err == io.EOF {
				// Send the last chunk with the correct ContentLength
				// otherwise Google doesn't know we've finished
				rx.ContentLength = start + n
				finished = true
				err = nil
			}
			reqSize = n
		}
		if err != nil {
			_ = rw.Close()
			return nil, err
		}

		// Transfer the chunk
		err = rx.f.pacer.Call(func() (bool, error) {
			fs.Debugf(rx.remote, "Sending chunk %d length %d", start, reqSize)
			StatusCode, err = rx.transferChunk(ctx, start, rw, reqSize)
			again, err := rx.f.shouldRetry(ctx, err)
			if StatusCode == statusResumeIncomplete || StatusCode == http.StatusCreated || StatusCode == http.StatusOK {
				again = false
				err = nil
			}
			return again, err
		})
		// If the server committed less than the whole chunk, send the rest.
		for round := 0; err == nil && StatusCode == statusResumeIncomplete && round < maxPartialRounds; round++ {
			committed := rx.committed
			if committed < 0 || committed >= start+reqSize {
				break // no Range header (assume all received) or all committed
			}
			if committed < start {
				err = fmt.Errorf("drive: resumable upload: server committed %d bytes, before chunk start %d", committed, start)
				break
			}
			off := committed - start
			fs.Debugf(rx.remote, "Server committed %d of %d bytes of chunk at %d: resending the rest", off, reqSize, start)
			rest := &offsetReadSeeker{rs: rw, off: off}
			err = rx.f.pacer.Call(func() (bool, error) {
				StatusCode, err = rx.transferChunk(ctx, committed, rest, reqSize-off)
				again, err := rx.f.shouldRetry(ctx, err)
				if StatusCode == statusResumeIncomplete || StatusCode == http.StatusCreated || StatusCode == http.StatusOK {
					again = false
					err = nil
				}
				return again, err
			})
			if err == nil && StatusCode == statusResumeIncomplete && rx.committed >= 0 && rx.committed <= committed {
				err = fserrors.RetryErrorf("drive: resumable upload made no progress at byte %d", committed)
			}
		}
		if err == nil && StatusCode == statusResumeIncomplete && rx.committed >= 0 {
			committed := rx.committed
			chunkEnd := start + reqSize
			switch {
			case committed < start:
				err = fmt.Errorf("drive: resumable upload: server committed %d bytes, before chunk start %d", committed, start)
			case committed > chunkEnd:
				err = fmt.Errorf("drive: resumable upload: server committed %d bytes, beyond chunk end %d", committed, chunkEnd)
			case committed < chunkEnd:
				err = fserrors.RetryErrorf("drive: resumable upload: chunk at %d not fully committed after %d attempts", start, maxPartialRounds+1)
			}
		}
		closeErr := rw.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}

		start += reqSize
	}
	// Resume or retry uploads that fail due to connection interruptions or
	// any 5xx errors, including:
	//
	// 500 Internal Server Error
	// 502 Bad Gateway
	// 503 Service Unavailable
	// 504 Gateway Timeout
	//
	// Use an exponential backoff strategy if any 5xx server error is
	// returned when resuming or retrying upload requests. These errors can
	// occur if a server is getting overloaded. Exponential backoff can help
	// alleviate these kinds of problems during periods of high volume of
	// requests or heavy network traffic.  Other kinds of requests should not
	// be handled by exponential backoff but you can still retry a number of
	// them. When retrying these requests, limit the number of times you
	// retry them. For example your code could limit to ten retries or less
	// before reporting an error.
	//
	// Handle 404 Not Found errors when doing resumable uploads by starting
	// the entire upload over from the beginning.
	if rx.ret == nil {
		return nil, fserrors.RetryErrorf("Incomplete upload - retry, last error %d", StatusCode)
	}
	return rx.ret, nil
}

// maxPartialRounds limits how many times the rest of a partly committed
// chunk is resent before giving up. Slow but steady progress is not enough;
// the chunk must be fully committed within these resends.
const maxPartialRounds = 5

// parseCommitted returns the number of bytes the server has committed
// from a resumable upload "Range: bytes=0-N" header. A missing header
// returns -1 with no error (callers assume the chunk was fully received,
// the long-standing behaviour). A present but unparseable header is an
// error: treating it like a missing one would advance past bytes the
// server may only partly have committed.
func parseCommitted(rangeHeader string) (int64, error) {
	if rangeHeader == "" {
		return -1, nil
	}
	after, ok := strings.CutPrefix(rangeHeader, "bytes=0-")
	if !ok {
		return -1, fmt.Errorf("drive: resumable upload: unrecognised Range header %q", rangeHeader)
	}
	end, err := strconv.ParseInt(after, 10, 64)
	if err != nil || end < 0 || end == math.MaxInt64 {
		return -1, fmt.Errorf("drive: resumable upload: unparseable Range header %q", rangeHeader)
	}
	return end + 1, nil
}

// offsetReadSeeker presents rs from offset off onwards, so that
// transferChunk's Seek(0, io.SeekStart) rewinds to off.
type offsetReadSeeker struct {
	rs  io.ReadSeeker
	off int64
}

func (o *offsetReadSeeker) Read(p []byte) (int, error) { return o.rs.Read(p) }

func (o *offsetReadSeeker) Seek(offset int64, whence int) (int64, error) {
	// Only io.SeekStart is supported; currently callers only use Seek(0, io.SeekStart).
	if whence == io.SeekStart {
		offset += o.off
	}
	n, err := o.rs.Seek(offset, whence)
	return n - o.off, err
}
