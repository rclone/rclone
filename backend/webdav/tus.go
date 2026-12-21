package webdav

/*
   Chunked upload based on the tus protocol for ownCloud Infinite Scale
   and OpenCloud
   See https://tus.io/protocols/resumable-upload
*/

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/rest"
)

func (o *Object) updateViaTus(ctx context.Context, in io.Reader, contentType string, src fs.ObjectInfo, options ...fs.OpenOption) (err error) {

	fn := filepath.Base(o.Remote())
	metadata := map[string]string{
		"filename": fn,
		"mtime":    strconv.FormatInt(src.ModTime(ctx).Unix(), 10),
		"filetype": contentType,
	}

	// Fingerprint is used to identify the upload when resuming. That is not yet implemented
	fingerprint := ""

	// create an upload from a file.
	upload, err := NewUpload(in, src.Size(), metadata, fingerprint)
	if err != nil {
		return err
	}

	// create the uploader.
	uploader, err := o.CreateUploader(ctx, upload, options...)
	if err == nil {
		// start the uploading process.
		err = uploader.Upload(ctx, options...)
	}

	return err
}

func (f *Fs) getTusLocationOrRetry(ctx context.Context, resp *http.Response, err error) (bool, string, error) {

	// resp is nil if the HTTP transaction failed before a response
	// was received, eg on connection refused or reset
	if resp != nil {
		switch resp.StatusCode {
		case 201:
			location := resp.Header.Get("Location")
			return false, location, nil
		case 412:
			return false, "", ErrVersionMismatch
		case 413:
			return false, "", ErrLargeUpload
		}
	}

	retry, err := f.shouldRetry(ctx, resp, err)
	return retry, "", err
}

// CreateUploader creates a new upload to the server.
func (o *Object) CreateUploader(ctx context.Context, u *Upload, options ...fs.OpenOption) (*Uploader, error) {
	if u == nil {
		return nil, ErrNilUpload
	}

	// if c.Config.Resume && len(u.Fingerprint) == 0 {
	//		return nil, ErrFingerprintNotSet
	//	}

	// Send the first chunk with the creation request (tus
	// creation-with-upload), which saves a round trip.
	first := make([]byte, min(max(u.size, 0), int64(o.fs.opt.ChunkSize)))
	if _, err := u.stream.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(u.stream, first); err != nil {
		return nil, fmt.Errorf("reading first chunk failed: %w", err)
	}
	l := int64(len(first))
	p := o.filePath()
	// cut the filename off
	dir, _ := filepath.Split(p)
	if dir == "" {
		dir = "/"
	}

	opts := rest.Opts{
		Method:        "POST",
		Path:          dir,
		NoResponse:    true,
		RootURL:       o.fs.endpointURL,
		ContentLength: &l,
		ContentType:   "application/offset+octet-stream",
		ExtraHeaders:  map[string]string{},
		Options:       options,
	}
	opts.ExtraHeaders["Upload-Length"] = strconv.FormatInt(u.size, 10)
	opts.ExtraHeaders["Upload-Metadata"] = u.EncodedMetadata()
	opts.ExtraHeaders["Tus-Resumable"] = "1.0.0"
	// opts.ExtraHeaders["mtime"] = strconv.FormatInt(src.ModTime(ctx).Unix(), 10)

	var tusLocation string
	var offset int64
	// rclone http call
	err := o.fs.pacer.CallNoRetry(func() (bool, error) {
		var retry bool
		opts.Body = bytes.NewReader(first)
		res, err := o.fs.srv.Call(ctx, &opts)
		retry, tusLocation, err = o.fs.getTusLocationOrRetry(ctx, res, err)
		if err == nil && tusLocation != "" {
			// Upload-Offset says how much of the body the server kept;
			// without it the upload starts from 0.
			offset, _ = strconv.ParseInt(res.Header.Get("Upload-Offset"), 10, 64)
		}
		return retry, err
	})
	if err != nil {
		return nil, fmt.Errorf("making upload directory failed: %w", err)
	}

	u.updateProgress(offset)
	uploader := NewUploader(o.fs, tusLocation, u, offset)

	return uploader, nil
}
