package dosya

import (
	"context"
	"fmt"
	"io"
	"path"
	"sync"
	"sync/atomic"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/multipart"
)

// target is where to upload a file to
type target struct {
	f      *Fs
	dirID  string
	remote string
	fileID *string // the file to make a new version of, if it is known
	times  fileTimes
}

// newTarget returns where to upload src to as remote, making the folder for it
// if that isn't there
func (f *Fs) newTarget(ctx context.Context, src fs.ObjectInfo, remote string, options []fs.OpenOption) (to target, err error) {
	to = target{f: f, remote: remote}
	if to.times, err = f.timesOf(ctx, src, options); err != nil {
		return to, err
	}
	dir, _ := dircache.SplitPath(remote)
	to.dirID, err = f.ensureDir(ctx, dir)
	return to, err
}

// name returns the name to upload the file with
func (to target) name() (string, error) {
	leaf := path.Base(to.remote)
	if to.fileID != nil {
		return to.f.opt.Enc.FromStandardName(leaf), nil // it keeps the one it has
	}
	return to.f.encodeName(leaf)
}

// object returns the file that was uploaded
func (to target) object(resp *api.UploadCompleteResponse) *Object {
	return &Object{
		fs:     to.f,
		remote: to.remote,
		file:   fileFromUpload(resp, to.times),
	}
}

// uploadFile uploads size bytes of in, which is src
func (f *Fs) uploadFile(ctx context.Context, in io.Reader, size int64, src fs.ObjectInfo, to target) (*api.UploadCompleteResponse, error) {
	if size == 0 || (size > 0 && size <= f.uploadCutoff(ctx)) {
		return f.uploadOneShot(ctx, in, size, fs.MimeType(ctx, src), to)
	}
	w, err := multipart.UploadMultipart(ctx, fs.NewOverrideRemote(src, to.remote), in, multipart.UploadMultipartOptions{Open: to})
	if err != nil {
		return nil, err
	}
	return w.(*chunkWriter).uploaded, nil
}

// OpenChunkWriter returns the chunk size and a ChunkWriter
//
// Pass in the remote and the src object
// You can also use options to hint at the desired chunk size
func (f *Fs) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	info, writer, err = opener{f}.OpenChunkWriter(ctx, remote, src, options...)
	// The chunks needn't be held in memory for this, so only the limit for all
	// files matters
	info.Concurrency = cap(f.parts)
	return info, writer, err
}

// opener opens uploads in parts for new files
type opener struct{ f *Fs }

// OpenChunkWriter starts an upload to remote, making the folder for it if that
// isn't there
func (o opener) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	err = o.f.again(func() error {
		to, err := o.f.newTarget(ctx, src, remote, options)
		if err != nil {
			return err
		}
		if to.fileID, err = o.f.otherSpelling(ctx, to); err != nil {
			return err
		}
		info, writer, err = to.OpenChunkWriter(ctx, remote, src, options...)
		return err
	})
	return info, writer, err
}

// OpenChunkWriter starts an upload in parts, the size of which is up to the
// server
func (to target) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	size := src.Size()
	resp, err := to.f.initUpload(ctx, size, fs.MimeType(ctx, src), to)
	if err != nil {
		return info, nil, err
	}
	w := &chunkWriter{f: to.f, to: to, sessionID: resp.SessionID, size: size}
	if layout := resp.Resumable; layout != nil {
		w.partSize, w.totalParts, w.parallel = layout.PartSize, layout.TotalParts, layout.ParallelParts
	}
	if w.partSize <= 0 || (size >= 0 && (w.totalParts <= 0 || w.partSize*int64(w.totalParts-1) >= size || size > w.partSize*int64(w.totalParts))) {
		_ = w.Abort(ctx)
		return info, nil, fmt.Errorf("invalid multipart layout from server: %d parts of %d bytes for %d bytes", w.totalParts, w.partSize, size)
	}
	info = fs.ChunkWriterInfo{
		ChunkSize:   w.partSize,
		Concurrency: max(to.f.opt.UploadConcurrency, 1),
	}
	fs.Debugf(remote, "Uploading in parts of %v", fs.SizeSuffix(w.partSize))
	return info, w, nil
}

// chunkWriter uploads a file in parts
type chunkWriter struct {
	f          *Fs
	to         target
	sessionID  string
	size       int64 // -1 if it isn't known
	partSize   int64
	totalParts int
	first      sync.Mutex // held while the first part is uploaded
	parallel   bool       // whether the server takes more than one part at a time, protected by first
	written    atomic.Int64
	uploaded   *api.UploadCompleteResponse // set by Close
}

// WriteChunk will write chunk number with reader bytes, where chunk number >= 0
func (w *chunkWriter) WriteChunk(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (n int64, err error) {
	if chunkNumber < 0 || (w.size >= 0 && chunkNumber >= w.totalParts) {
		return 0, fmt.Errorf("invalid chunk number %d of %d", chunkNumber, w.totalParts)
	}
	got, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("failed to find size of chunk %d: %w", chunkNumber, err)
	}
	size, total := w.partSize, 0
	switch {
	case w.size < 0 && got < size:
		size, total = got, chunkNumber+1 // it is the last one
	case w.size >= 0 && chunkNumber == w.totalParts-1:
		size = w.size - w.partSize*int64(chunkNumber)
	}
	if got != size {
		return 0, fmt.Errorf("expected %d bytes in chunk %d, but got %d: %w", size, chunkNumber, got, io.ErrUnexpectedEOF)
	}

	w.first.Lock()
	if w.parallel {
		w.first.Unlock()
	} else {
		// The server starts the storage upload when it gets the first part and
		// would lose any others that it gets before that is done
		defer func() {
			w.parallel = w.parallel || err == nil
			w.first.Unlock()
		}()
	}
	select {
	case w.f.parts <- struct{}{}:
		defer func() { <-w.f.parts }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if err = w.f.uploadPart(ctx, reader, size, w.sessionID, chunkNumber+1, total); err != nil {
		return 0, err
	}
	w.written.Add(size)
	return size, nil
}

// Close complete chunked writer finalising the file.
func (w *chunkWriter) Close(ctx context.Context) (err error) {
	written, total := w.written.Load(), 0
	if w.size < 0 {
		total = int((written + w.partSize - 1) / w.partSize)
	} else if written != w.size {
		return fmt.Errorf("expected %d bytes in all chunks, but got %d: %w", w.size, written, io.ErrUnexpectedEOF)
	}
	w.uploaded, err = w.f.completeUpload(ctx, w.sessionID, total, w.to.times)
	w.f.listings.wrote(w.to.dirID)
	if err != nil {
		return w.f.retryIfGone(err)
	}
	// rclone is going to ask for the file next
	w.f.listings.noteFile(w.to.dirID, w.to.remote, fileFromUpload(w.uploaded, w.to.times))
	return nil
}

// Abort chunk write
//
// You can and should call Abort without calling Close.
func (w *chunkWriter) Abort(ctx context.Context) error {
	if w.uploaded == nil {
		w.f.abortUpload(ctx, w.sessionID)
	}
	return nil
}
