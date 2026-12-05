//go:build !plan9 && !solaris && !js

package oracleobjectstorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ncw/swift/v2"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
	"github.com/rclone/rclone/fs"
)

type markerDirectory struct {
	object *Object
	dir    *fs.Dir
}

func newDirectory(remote string, size int64, object *Object) *markerDirectory {
	return &markerDirectory{
		object: object,
		dir:    fs.NewDir(remote, time.Time{}).SetSize(size),
	}
}

func (d *markerDirectory) Fs() fs.Info {
	return d.object.fs
}

func (d *markerDirectory) String() string {
	return d.dir.String()
}

func (d *markerDirectory) Remote() string {
	return d.dir.Remote()
}

func (d *markerDirectory) ModTime(ctx context.Context) time.Time {
	defaultTime := time.Time(fs.GetConfig(ctx).DefaultTime)
	if d.object.fs.ci.UseServerModTime && !d.object.lastModified.IsZero() {
		return d.object.lastModified
	}
	if err := d.object.readMetaData(ctx); err != nil {
		if !errors.Is(err, fs.ErrorObjectNotFound) {
			fs.Logf(d, "Failed to read directory marker metadata: %v", err)
		}
		return defaultTime
	}
	if !d.object.fs.ci.UseServerModTime {
		if value, ok := d.object.meta[metaMtime]; ok && value != "" {
			modTime, err := swift.FloatStringToTime(value)
			if err == nil {
				return modTime
			}
			fs.Logf(d, "Failed to read directory mtime from marker: %v", err)
		}
	}
	if !d.object.lastModified.IsZero() {
		return d.object.lastModified
	}
	return defaultTime
}

func (d *markerDirectory) Size() int64 {
	return d.dir.Size()
}

func (d *markerDirectory) Items() int64 {
	return d.dir.Items()
}

func (d *markerDirectory) ID() string {
	return d.dir.ID()
}

func (d *markerDirectory) SetModTime(ctx context.Context, modTime time.Time) error {
	return d.object.setMarkerModTime(ctx, d.Remote(), modTime)
}

// removeDirectoryMarker deletes an empty marker if the prefix has no children.
func (f *Fs) removeDirectoryMarker(ctx context.Context, bucket, directory string) error {
	markerName := directory + "/"
	var etag *string
	err := f.list(ctx, bucket, directory, "", false, true, 2, true,
		func(_ string, object *objectstorage.ObjectSummary, _ bool) error {
			if *object.Name != markerName || object.Size == nil || *object.Size != 0 {
				return fs.ErrorDirectoryNotEmpty
			}
			etag = object.Etag
			return nil
		})
	// A markerless directory disappears when its last child is moved or removed.
	// The directory move fallback still calls Rmdir on that path.
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if etag == nil || *etag == "" {
		return fmt.Errorf("cannot safely remove directory marker %q without its ETag", markerName)
	}
	req := objectstorage.DeleteObjectRequest{
		NamespaceName: new(f.opt.Namespace),
		BucketName:    new(bucket),
		ObjectName:    new(markerName),
		IfMatch:       etag,
	}
	err = f.pacer.Call(func() (bool, error) {
		resp, err := f.srv.DeleteObject(ctx, req)
		return shouldRetry(ctx, resp.HTTPResponse(), err)
	})
	var svcErr common.ServiceError
	if errors.As(err, &svcErr) && svcErr.GetHTTPStatusCode() == http.StatusNotFound {
		return nil
	}
	return err
}

// setMarkerModTime writes an empty marker without requiring CopyObject permissions.
func (o *Object) setMarkerModTime(ctx context.Context, dir string, modTime time.Time) error {
	f := o.fs
	bucketName, markerPath := o.split()
	for attempt := 0; ; attempt++ {
		req := objectstorage.PutObjectRequest{
			NamespaceName: new(f.opt.Namespace),
			BucketName:    new(bucketName),
			ObjectName:    new(markerPath),
			ContentLength: new(int64(0)),
		}
		info, err := o.headObject(ctx)
		switch {
		case errors.Is(err, fs.ErrorObjectNotFound):
			_, directory := f.split(dir)
			found := false
			err = f.list(ctx, bucketName, directory, f.rootDirectory, false, false, 1, false,
				func(_ string, _ *objectstorage.ObjectSummary, _ bool) error {
					found = true
					return nil
				})
			if err != nil {
				return err
			}
			if !found {
				return fs.ErrorDirNotFound
			}
			req.IfNoneMatch = new("*")
			req.StorageTier, _ = objectstorage.GetMappingPutObjectStorageTierEnum(f.opt.StorageTier)
		case err != nil:
			return err
		default:
			// A slash-suffixed object can contain data. Only replace verified empty objects.
			if info.ContentLength == nil || *info.ContentLength != 0 || info.ETag == nil || *info.ETag == "" {
				return nil
			}
			req.IfMatch = info.ETag
			req.OpcMeta = info.OpcMeta
			req.ContentType = info.ContentType
			req.ContentLanguage = info.ContentLanguage
			req.ContentEncoding = info.ContentEncoding
			req.ContentDisposition = info.ContentDisposition
			req.CacheControl = info.CacheControl
			req.StorageTier = objectstorage.PutObjectStorageTierEnum(info.StorageTier)
		}

		if req.OpcMeta == nil {
			req.OpcMeta = make(map[string]string)
		}
		req.OpcMeta[metaMtime] = swift.TimeToFloatString(modTime)
		useBYOKPutObject(f, &req)
		var resp objectstorage.PutObjectResponse
		err = f.pacer.Call(func() (bool, error) {
			req.PutObjectBody = io.NopCloser(strings.NewReader(""))
			var err error
			resp, err = f.srv.PutObject(ctx, req)
			return shouldRetry(ctx, resp.HTTPResponse(), err)
		})
		if err == nil {
			o.meta = req.OpcMeta
			if resp.LastModified != nil {
				o.lastModified = resp.LastModified.Time
			}
			return nil
		}
		var svcErr common.ServiceError
		if attempt == 0 && errors.As(err, &svcErr) && svcErr.GetHTTPStatusCode() == http.StatusPreconditionFailed {
			// The marker changed while we were preparing the write. Read its new state.
			continue
		}
		return err
	}
}

var (
	_ fs.Directory   = (*markerDirectory)(nil)
	_ fs.SetModTimer = (*markerDirectory)(nil)
)
