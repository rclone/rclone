// Package s3 implements an s3 server for rclone
package s3

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/ncw/swift/v2"
	"github.com/rclone/gofakes3"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	fshash "github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

var (
	emptyPrefix = &gofakes3.Prefix{}
)

// tempObjectPrefix is reserved for serve s3's temporary objects: an object
// whose leaf name starts with it is hidden from S3 listings.
const tempObjectPrefix = ".rclone_temp_"

// putObjectPrefix is prepended to the leaf name of the temporary object a
// PutObject upload is written to before it is renamed into place.
const putObjectPrefix = tempObjectPrefix + "put_"

// s3Backend implements the gofacess3.Backend interface to make an S3
// backend for gofakes3. It also implements gofakes3.MultipartBackend so that
// multipart uploads stream straight through to the underlying Fs via
// PutStream, instead of being buffered in memory by gofakes3.
type s3Backend struct {
	s *Server

	tenantsMu sync.Mutex
	tenants   map[string]*tenant // per-user state by tenant ID

	// warnMaxUploadsOnce logs a single NOTICE the first time a multipart
	// upload is refused by --multipart-max-uploads.
	warnMaxUploadsOnce sync.Once

	// warnInMemoryOnce logs a single NOTICE the first time a multipart
	// upload falls back to being buffered in memory.
	warnInMemoryOnce sync.Once

	reaperQuit chan struct{} // closed to stop the abandoned upload reaper
	reaperStop sync.Once

	commitLocks pathLocks // serialises moving objects into place, see commitObject
}

// tenant is the state kept between requests for one user of the server.
//
// Anything remembered about a user's objects or uploads must be reached
// through their tenant, as different users may be serving different
// backends.
type tenant struct {
	b  *s3Backend
	id string

	// uploads tracks in-flight streaming multipart uploads,
	// keyed by gofakes3.UploadID.
	uploads sync.Map

	// nUploads counts the in-flight uploads, limited by
	// --multipart-max-uploads.
	nUploads atomic.Int64

	// budget limits the memory buffered by all the multipart uploads,
	// set by --multipart-streaming-buffer-total.
	budget *bufferBudget

	// meta is the stored metadata of objects, by object path, and
	// the directory markers put, by directory path.
	meta *lru.Cache[string, objectMeta]
}

// objectMeta is the metadata stored for an object, with the size and
// modification time the object had when it was stored.
type objectMeta struct {
	meta        map[string]string
	hash        []byte  // the ETag of the object, if not its hash
	partSizes   []int64 // the sizes of the parts of an object made by a multipart upload
	size        int64
	modTime     time.Time
	dirMarker   bool // a directory marker was put for the directory at this path
	noDirMarker bool // the directory marker of the directory at this path was deleted, with --directory-markers
}

// newMetadataStore makes a store for the metadata of up to maxObjects
// objects, forgetting that of the least recently used after that. If
// maxObjects <= 0 there is no limit.
func newMetadataStore(maxObjects int) *lru.Cache[string, objectMeta] {
	if maxObjects <= 0 {
		maxObjects = math.MaxInt
	}
	meta, err := lru.New[string, objectMeta](maxObjects)
	if err != nil {
		panic(err) // only fails if maxObjects <= 0
	}
	return meta
}

// newBackend creates a new SimpleBucketBackend.
func newBackend(s *Server) *s3Backend {
	return &s3Backend{
		s:          s,
		tenants:    map[string]*tenant{},
		reaperQuit: make(chan struct{}),
	}
}

// tenant returns the state of the user making the request in ctx.
func (b *s3Backend) tenant(ctx context.Context) *tenant {
	id := b.s.getTenant(ctx)
	b.tenantsMu.Lock()
	defer b.tenantsMu.Unlock()
	t, ok := b.tenants[id]
	if !ok {
		t = &tenant{
			b:      b,
			id:     id,
			budget: newBufferBudget(int64(b.s.opt.MultipartStreamingBufferTotal)),
			meta:   newMetadataStore(b.s.opt.MetadataMaxObjects),
		}
		b.tenants[id] = t
	}
	return t
}

// allTenants returns the state of every user seen so far.
func (b *s3Backend) allTenants() []*tenant {
	b.tenantsMu.Lock()
	defer b.tenantsMu.Unlock()
	return slices.Collect(maps.Values(b.tenants))
}

// context returns a context for requests made on behalf of t.
func (t *tenant) context() context.Context {
	return context.WithValue(context.Background(), ctxKeyAccessKeyID, t.id)
}

// getMeta returns the stored metadata of node, the object at fp.
//
// Nothing is returned if the object has changed since the metadata was
// stored, as it has been replaced by something other than this user.
func (t *tenant) getMeta(ctx context.Context, fp string, node vfs.Node) (om objectMeta, ok bool) {
	return t.getMetaFor(ctx, fp, node.VFS().Fs(), node.Size(), node.ModTime())
}

// getMetaFor returns the stored metadata of the object at fp in f
// which has the size and modTime given, as getMeta does.
func (t *tenant) getMetaFor(ctx context.Context, fp string, f fs.Info, size int64, modTime time.Time) (om objectMeta, ok bool) {
	om, ok = t.meta.Get(fp)
	if !ok || om.dirMarker || om.noDirMarker || om.size != size {
		return objectMeta{}, false
	}
	window := fs.GetModifyWindow(ctx, f)
	if window != fs.ModTimeNotSupported {
		if dt := modTime.Sub(om.modTime); dt < -window || dt > window {
			return objectMeta{}, false
		}
	}
	return om, true
}

// getMetaBySize returns the stored metadata of the object at fp which
// has the size given, without checking its modification time.
func (t *tenant) getMetaBySize(fp string, size int64) (om objectMeta, ok bool) {
	om, ok = t.meta.Get(fp)
	if !ok || om.dirMarker || om.noDirMarker || om.size != size {
		return objectMeta{}, false
	}
	return om, true
}

// storeMeta stores meta as the metadata of the object at fp in _vfs.
//
// If meta has a modification time in the "X-Amz-Meta-Mtime" user
// metadata, or failing that in "mtime", the object's modification time
// is set to it, returning any error. "mtime" isn't user metadata so it
// is removed from meta.
//
// Any "Last-Modified" in meta is dropped: gofakes3 sets it to the time
// of the request, and caching it would make HeadObject and GetObject
// report that instead of the object's modification time.
func (t *tenant) storeMeta(_vfs *vfs.VFS, fp string, meta map[string]string) (err error) {
	return t.storeObjectMeta(_vfs, fp, objectMeta{meta: meta})
}

// storeObjectMeta stores om as the metadata of the object at fp in
// _vfs, as storeMeta does.
func (t *tenant) storeObjectMeta(_vfs *vfs.VFS, fp string, om objectMeta) (err error) {
	meta := om.meta
	delete(meta, "Last-Modified")
	mtime, ok := meta["X-Amz-Meta-Mtime"]
	if !ok {
		mtime = meta["mtime"]
	}
	delete(meta, "mtime")
	if ti, parseErr := swift.FloatStringToTime(mtime); mtime != "" && parseErr == nil {
		err = _vfs.Chtimes(fp, ti, ti)
	}
	// Stat after setting the modification time as getMeta compares with it
	node, statErr := _vfs.Stat(fp)
	if statErr != nil {
		t.removeMeta(fp)
		return err
	}
	om.size, om.modTime = node.Size(), node.ModTime()
	t.meta.Add(fp, om)
	return err
}

// Check s3Backend satisfies the optional interface
var _ gofakes3.ObjectTaggingBackend = (*s3Backend)(nil)

// SetObjectTagging sets the tags of an existing object, which are kept
// with its metadata.
func (b *s3Backend) SetObjectTagging(ctx context.Context, bucketName, objectName string, tagging string) error {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return err
	}
	fp, err := bucketObjectPath(bucketName, objectName)
	if err != nil {
		return err
	}
	node, err := _vfs.Stat(fp)
	if err != nil {
		return notFound(err, gofakes3.KeyNotFound(objectName))
	}
	if !node.IsFile() {
		return gofakes3.KeyNotFound(objectName)
	}
	t := b.tenant(ctx)
	om, _ := t.getMeta(ctx, fp, node)
	meta := maps.Clone(om.meta)
	if meta == nil {
		meta = map[string]string{}
	}
	if tagging == "" {
		delete(meta, gofakes3.TaggingMetadataKey)
	} else {
		meta[gofakes3.TaggingMetadataKey] = tagging
	}
	om.meta = meta
	return t.storeObjectMeta(_vfs, fp, om)
}

// removeMeta forgets the metadata of the object at fp, or the
// directory marker of the directory at fp.
func (t *tenant) removeMeta(fp string) {
	t.meta.Remove(fp)
}

// storeDirMarker records that a directory marker was put for the
// directory at fp, so it is listed while the directory holds other
// keys.
func (t *tenant) storeDirMarker(fp string) {
	t.meta.Add(fp, objectMeta{dirMarker: true})
}

// hasDirMarker reports whether the directory at fp has a directory
// marker: one was put for it, or --directory-markers is set and it
// hasn't been deleted.
func (t *tenant) hasDirMarker(fp string) bool {
	om, ok := t.meta.Get(fp)
	if t.b.s.opt.DirectoryMarkers {
		return !ok || !om.noDirMarker
	}
	return ok && om.dirMarker
}

// removeDirMarkers forgets the directory markers of every user below
// the directory dir.
func (b *s3Backend) removeDirMarkers(dir string) {
	for _, t := range b.allTenants() {
		for _, fp := range t.meta.Keys() {
			if strings.HasPrefix(fp, dir+"/") {
				t.meta.Remove(fp)
			}
		}
	}
}

// ListBuckets always returns the default bucket.
func (b *s3Backend) ListBuckets(ctx context.Context) ([]gofakes3.BucketInfo, error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	dirEntries, err := getDirEntries("/", _vfs)
	if err != nil {
		return nil, err
	}
	var response []gofakes3.BucketInfo
	for _, entry := range dirEntries {
		if entry.IsDir() {
			response = append(response, gofakes3.BucketInfo{
				Name:         entry.Name(),
				CreationDate: gofakes3.NewContentTime(entry.ModTime()),
			})
		}
		// FIXME: handle files in root dir
	}

	return response, nil
}

// ListBucket lists the objects in the given bucket.
func (b *s3Backend) ListBucket(ctx context.Context, bucket string, prefix *gofakes3.Prefix, page gofakes3.ListBucketPage) (*gofakes3.ObjectList, error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	_, err = _vfs.Stat(bucket)
	if err != nil {
		return nil, notFound(err, gofakes3.BucketNotFound(bucket))
	}
	if prefix == nil {
		prefix = emptyPrefix
	}

	response := gofakes3.NewObjectList()
	// Keys can't start with "/" so such a prefix matches nothing
	if strings.HasPrefix(prefix.Prefix, "/") {
		return response, nil
	}

	err = b.listPage(ctx, _vfs, bucket, prefix.Prefix, prefix.Delimiter, page, response)
	if err == gofakes3.ErrNoSuchKey {
		// AWS just returns an empty list
		response = gofakes3.NewObjectList()
	} else if err != nil {
		return nil, err
	}

	return response, nil
}

// formatHeaderTime makes an timestamp which is the same as that used by AWS.
//
// This is like RFC1123 always in UTC, but has GMT instead of UTC
func formatHeaderTime(t time.Time) string {
	return t.UTC().Format("Mon, 02 Jan 2006 15:04:05") + " GMT"
}

// notFound returns notFoundErr if err means the path doesn't exist and
// err otherwise, so that a failure reading the remote is reported to
// the client as an error and not as a missing bucket or key.
func notFound(err error, notFoundErr error) error {
	if errors.Is(err, vfs.ENOENT) {
		return notFoundErr
	}
	return err
}

// HeadObject returns the fileinfo for the given object name.
//
// Note that the metadata is not supported yet.
func (b *s3Backend) HeadObject(ctx context.Context, bucketName, objectName string) (*gofakes3.Object, error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	_, err = _vfs.Stat(bucketName)
	if err != nil {
		return nil, notFound(err, gofakes3.BucketNotFound(bucketName))
	}

	if fp, isMarker, err := bucketDirMarkerPath(bucketName, objectName); isMarker {
		if err != nil {
			return nil, err
		}
		return b.dirMarkerObject(_vfs, fp, objectName)
	}
	fp, err := bucketObjectPath(bucketName, objectName)
	if err != nil {
		return nil, err
	}
	if useRemote(ctx, _vfs, fp) {
		o, err := directObject(ctx, _vfs, fp, objectName)
		if err != nil {
			return nil, err
		}
		if o != nil {
			return b.remoteObjectInfo(ctx, _vfs, fp, objectName, o), nil
		}
	}
	node, err := _vfs.Stat(fp)
	if err != nil {
		if o := remoteObject(ctx, _vfs, fp, err); o != nil {
			return b.remoteObjectInfo(ctx, _vfs, fp, objectName, o), nil
		}
		return nil, notFound(err, gofakes3.KeyNotFound(objectName))
	}

	if !node.IsFile() {
		return nil, gofakes3.KeyNotFound(objectName)
	}

	// node.DirEntry() is nil while the file is still being uploaded to the
	// backing remote (e.g. just after a multipart upload, before the VFS
	// writeback completes). In that window the file already exists in the VFS
	// and is returned by ListBucket, so serve its metadata from the node
	// rather than returning a spurious 404. getFileHashByte already falls back
	// to hashing the VFS cache when the backing object is not available yet.
	entry := node.DirEntry()
	size := node.Size()
	hash := getFileHashByte(node, b.s.etagHash(_vfs))

	mimeType := fs.MimeTypeFromName(objectName)
	if fobj, ok := entry.(fs.Object); ok {
		mimeType = fs.MimeType(context.Background(), fobj)
	}

	meta := map[string]string{
		"Last-Modified": formatHeaderTime(node.ModTime()),
		"Content-Type":  mimeType,
	}

	var partSizes []int64
	if om, ok := b.tenant(ctx).getMeta(ctx, fp, node); ok {
		maps.Copy(meta, om.meta)
		if om.hash != nil {
			hash = om.hash
		}
		partSizes = om.partSizes
	}

	return &gofakes3.Object{
		Name:      objectName,
		Hash:      hash,
		Metadata:  meta,
		Size:      size,
		Contents:  noOpReadCloser{},
		PartSizes: partSizes,
	}, nil
}

// GetObject fetches the object from the filesystem.
func (b *s3Backend) GetObject(ctx context.Context, bucketName, objectName string, rangeRequest *gofakes3.ObjectRangeRequest) (obj *gofakes3.Object, err error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return nil, err
	}
	_, err = _vfs.Stat(bucketName)
	if err != nil {
		return nil, notFound(err, gofakes3.BucketNotFound(bucketName))
	}

	if fp, isMarker, err := bucketDirMarkerPath(bucketName, objectName); isMarker {
		if err != nil {
			return nil, err
		}
		if _, err := rangeRequest.Range(0); err != nil {
			return nil, err
		}
		return b.dirMarkerObject(_vfs, fp, objectName)
	}
	fp, err := bucketObjectPath(bucketName, objectName)
	if err != nil {
		return nil, err
	}
	if useRemote(ctx, _vfs, fp) {
		o, err := directObject(ctx, _vfs, fp, objectName)
		if err != nil {
			return nil, err
		}
		if o != nil {
			return b.openRemoteObject(ctx, _vfs, fp, objectName, o, rangeRequest)
		}
	}
	node, err := _vfs.Stat(fp)
	if err != nil {
		if o := remoteObject(ctx, _vfs, fp, err); o != nil {
			return b.openRemoteObject(ctx, _vfs, fp, objectName, o, rangeRequest)
		}
		return nil, notFound(err, gofakes3.KeyNotFound(objectName))
	}

	if !node.IsFile() {
		return nil, gofakes3.KeyNotFound(objectName)
	}

	// As in HeadObject, node.DirEntry() may be nil while the file is still
	// being written back to the backing remote. The data is readable from the
	// VFS cache via file.Open regardless, so serve it instead of 404ing.
	entry := node.DirEntry()
	file := node.(*vfs.File)

	size := node.Size()
	hash := getFileHashByte(node, b.s.etagHash(_vfs))

	in, err := file.Open(os.O_RDONLY)
	if err != nil {
		return nil, gofakes3.ErrInternal
	}
	defer func() {
		// If an error occurs, the caller may not have access to Object.Body in order to close it:
		if err != nil {
			_ = in.Close()
		}
	}()

	var rdr io.ReadCloser = in
	rnge, err := rangeRequest.Range(size)
	if err != nil {
		return nil, err
	}

	if rnge != nil {
		if _, err := in.Seek(rnge.Start, io.SeekStart); err != nil {
			return nil, err
		}
		rdr = limitReadCloser(rdr, in.Close, rnge.Length)
	}

	mimeType := fs.MimeTypeFromName(objectName)
	if fobj, ok := entry.(fs.Object); ok {
		mimeType = fs.MimeType(context.Background(), fobj)
	}

	meta := map[string]string{
		"Last-Modified": formatHeaderTime(node.ModTime()),
		"Content-Type":  mimeType,
	}

	var partSizes []int64
	if om, ok := b.tenant(ctx).getMeta(ctx, fp, node); ok {
		maps.Copy(meta, om.meta)
		if om.hash != nil {
			hash = om.hash
		}
		partSizes = om.partSizes
	}

	return &gofakes3.Object{
		Name:      objectName,
		Hash:      hash,
		Metadata:  meta,
		Size:      size,
		Range:     rnge,
		Contents:  rdr,
		PartSizes: partSizes,
	}, nil
}

// remoteObject returns the object at fp on the remote of _vfs when the
// VFS did not find it (statErr is ENOENT), or nil.
//
// The VFS finds a file only in its listing of the parent directory. A
// listing can leave out an object which exists: a listing of the remote
// which another writer did not see yet, or an incomplete listing. The
// VFS then keeps that listing for --dir-cache-time, and HEAD and GET
// would return 404 for an object which a direct read finds. A client
// which reads an object just after it wrote it, as the s3 backend does
// after each upload, then fails the upload.
func remoteObject(ctx context.Context, _vfs *vfs.VFS, fp string, statErr error) fs.Object {
	if !errors.Is(statErr, vfs.ENOENT) {
		return nil
	}
	o, err := _vfs.Fs().NewObject(ctx, fp)
	if err != nil {
		return nil
	}
	fs.Debugf(fp, "serve s3: object not in the VFS directory listing, found on the remote")
	return o
}

// useRemote reports whether HEAD, GET and DELETE of the key at fp read
// and remove the object on the remote directly instead of through the
// VFS.
//
// The VFS finds a file only in the listing of its directory, and lists
// the whole directory again when that listing is older than
// --dir-cache-time. That takes seconds for a directory of tens of
// thousands of objects, and blocks every other request for the
// directory meanwhile. With --vfs-cache-mode off the VFS writes straight
// to the remote, so once a write through this server has returned the
// remote has it, and the VFS never holds data which the remote doesn't.
// With a VFS cache, files still being written back exist only in the
// VFS, so the VFS must be asked.
//
// Metadata files made by --vfs-metadata-extension exist only in the
// VFS.
//
// The VFS also applies the filters to the names it finds. The remote
// does not, so with filters the VFS must be asked.
func useRemote(ctx context.Context, _vfs *vfs.VFS, fp string) bool {
	if _vfs.Opt.CacheMode != vfscommon.CacheModeOff {
		return false
	}
	if ext := _vfs.Opt.MetadataExtension; ext != "" && strings.HasSuffix(fp, ext) {
		return false
	}
	if !filter.GetConfig(ctx).InActive() {
		return false
	}
	return true
}

// missNeedsVFS returns whether the VFS must look for a name which the
// remote does not have exactly. With --vfs-case-insensitive the VFS
// finds a name which differs only in case, and with Unicode
// normalization one which differs only in its normalization.
func missNeedsVFS(ctx context.Context, _vfs *vfs.VFS) bool {
	return _vfs.Opt.CaseInsensitive || !fs.GetConfig(ctx).NoUnicodeNormalization
}

// directObject reads the object at fp from the remote of _vfs, for the
// key objectName.
//
// If the remote has no object at fp, which includes fp being a
// directory, it returns a nil object and no error when the VFS must
// look for the name (see missNeedsVFS), and gofakes3.KeyNotFound
// otherwise.
func directObject(ctx context.Context, _vfs *vfs.VFS, fp, objectName string) (fs.Object, error) {
	o, err := _vfs.Fs().NewObject(ctx, fp)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) || errors.Is(err, fs.ErrorNotAFile) {
		if missNeedsVFS(ctx, _vfs) {
			return nil, nil
		}
		return nil, gofakes3.KeyNotFound(objectName)
	}
	return o, err
}

// remoteObjectInfo returns the S3 object for o, the object at fp read
// from the remote, without its contents.
func (b *s3Backend) remoteObjectInfo(ctx context.Context, _vfs *vfs.VFS, fp, objectName string, o fs.Object) *gofakes3.Object {
	size, modTime := o.Size(), o.ModTime(ctx)
	obj := &gofakes3.Object{
		Name: objectName,
		Hash: getFileHashByte(o, b.s.etagHash(_vfs)),
		Metadata: map[string]string{
			"Last-Modified": formatHeaderTime(modTime),
			"Content-Type":  fs.MimeType(ctx, o),
		},
		Size:     size,
		Contents: noOpReadCloser{},
	}
	// With --no-modtime the VFS gives a file the modification time of
	// its directory, and the metadata was stored with that time, so it
	// can only be matched by size.
	var om objectMeta
	var ok bool
	if _vfs.Opt.NoModTime {
		om, ok = b.tenant(ctx).getMetaBySize(fp, size)
	} else {
		om, ok = b.tenant(ctx).getMetaFor(ctx, fp, _vfs.Fs(), size, modTime)
	}
	if ok {
		maps.Copy(obj.Metadata, om.meta)
		if om.hash != nil {
			obj.Hash = om.hash
		}
		obj.PartSizes = om.partSizes
	}
	return obj
}

// openRemoteObject returns the S3 object for o, the object at fp read
// from the remote, with the contents of the range in rangeRequest.
func (b *s3Backend) openRemoteObject(ctx context.Context, _vfs *vfs.VFS, fp, objectName string, o fs.Object, rangeRequest *gofakes3.ObjectRangeRequest) (*gofakes3.Object, error) {
	rnge, err := rangeRequest.Range(o.Size())
	if err != nil {
		return nil, err
	}
	var options []fs.OpenOption
	if rnge != nil {
		options = append(options, &fs.RangeOption{Start: rnge.Start, End: rnge.Start + rnge.Length - 1})
	}
	in, err := o.Open(ctx, options...)
	if err != nil {
		return nil, gofakes3.ErrInternal
	}
	obj := b.remoteObjectInfo(ctx, _vfs, fp, objectName, o)
	obj.Range = rnge
	obj.Contents = in
	return obj, nil
}

// dirMarkerObject returns the empty object the directory marker key
// objectName stands for if its directory fp exists.
func (b *s3Backend) dirMarkerObject(_vfs *vfs.VFS, fp, objectName string) (*gofakes3.Object, error) {
	node, err := _vfs.Stat(fp)
	if err != nil {
		return nil, notFound(err, gofakes3.KeyNotFound(objectName))
	}
	if !node.IsDir() {
		return nil, gofakes3.KeyNotFound(objectName)
	}
	return &gofakes3.Object{
		Name: objectName,
		Hash: emptyHash(b.s.etagHash(_vfs)),
		Metadata: map[string]string{
			"Last-Modified": formatHeaderTime(node.ModTime()),
			"Content-Type":  "application/x-directory",
		},
		Size:     0,
		Contents: noOpReadCloser{},
	}, nil
}

// putDirMarker makes the directory fp the directory marker key
// objectName stands for. A directory marker can't hold data.
func putDirMarker(_vfs *vfs.VFS, fp, objectName string, input io.Reader) error {
	// Read to the end of an empty input so any checksum of it is
	// checked, but no further.
	n, err := io.Copy(io.Discard, io.LimitReader(input, 1))
	if err != nil {
		return err
	}
	if n != 0 {
		return gofakes3.ErrorMessagef(gofakes3.ErrInvalidArgument, "Directory marker %q must be empty", objectName)
	}
	if node, err := _vfs.Stat(fp); err == nil && !node.IsDir() {
		return errParentIsObject(strings.TrimSuffix(objectName, "/"))
	}
	_, err = mkdirRecursive(fp, _vfs)
	return err
}

// TouchObject creates or updates meta on specified object.
func (b *s3Backend) TouchObject(ctx context.Context, fp string, meta map[string]string) (result gofakes3.PutObjectResult, err error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return result, err
	}
	_, err = _vfs.Stat(fp)
	if err == vfs.ENOENT {
		f, err := _vfs.Create(fp)
		if err != nil {
			return result, err
		}
		_ = f.Close()
		return b.TouchObject(ctx, fp, meta)
	} else if err != nil {
		return result, err
	}

	_, err = _vfs.Stat(fp)
	if err != nil {
		return result, err
	}

	return result, b.tenant(ctx).storeMeta(_vfs, fp, meta)
}

// PutObject creates or overwrites the object with the given name.
//
// A failed or interrupted upload should never disturb what is stored
// at the key.
func (b *s3Backend) PutObject(
	ctx context.Context,
	bucketName, objectName string,
	meta map[string]string,
	input io.Reader, size int64,
) (result gofakes3.PutObjectResult, err error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return result, err
	}
	_, err = _vfs.Stat(bucketName)
	if err != nil {
		return result, notFound(err, gofakes3.BucketNotFound(bucketName))
	}

	if fp, isMarker, err := bucketDirMarkerPath(bucketName, objectName); isMarker {
		if err != nil {
			return result, err
		}
		if b.s.etagHash(_vfs) != fshash.MD5 {
			result.ETag = quoteETag(emptyHash(b.s.etagHash(_vfs)))
		}
		if err := putDirMarker(_vfs, fp, objectName, input); err != nil {
			return result, err
		}
		b.tenant(ctx).storeDirMarker(fp)
		return result, nil
	}
	fp, err := bucketObjectPath(bucketName, objectName)
	if err != nil {
		return result, err
	}
	if node, err := _vfs.Stat(fp); err == nil && node.IsDir() {
		return result, errIsDirectory(objectName)
	}
	objectDir := path.Dir(fp)
	// _, err = db.fs.Stat(objectDir)
	// if err == vfs.ENOENT {
	// 	fs.Errorf(objectDir, "PutObject failed: path not found")
	// 	return result, gofakes3.KeyNotFound(objectName)
	// }

	var madeDir string
	if objectDir != "." {
		madeDir, err = mkdirRecursive(objectDir, _vfs)
		if err != nil {
			removeMadeDirs(objectDir, madeDir, _vfs)
			return result, err
		}
	}

	// Upload via a temporary object renamed into place if needed. The handle
	// is opened read-write, which the VFS routes through the cache - where a
	// failed upload commits what it has on Close and can't be abandoned -
	// from --vfs-cache-mode minimal up, not just writes.
	fsys := _vfs.Fs()
	tmpFp := fp
	if (fsys.Features().PartialUploads || _vfs.Opt.CacheMode >= vfscommon.CacheModeMinimal) && operations.CanServerSideMove(fsys) {
		tmpFp = path.Join(objectDir, putObjectPrefix+uuid.New().String())
	}

	// cleanup discards a failed upload, removing the temporary object
	// (never the object at fp), any stale VFS state for fp and the
	// directories made for it, which would be listed as directory
	// markers.
	cleanup := func() {
		if tmpFp != fp {
			b.forgetPath(_vfs, tmpFp)
			_ = _vfs.Remove(tmpFp)
		} else {
			b.forgetPath(_vfs, fp)
		}
		removeMadeDirs(objectDir, madeDir, _vfs)
	}

	// With MD5 ETags gofakes3 returns the MD5 of the data, which is
	// kept with the metadata if the remote can't give it, so HEAD
	// returns it too.
	var md5Hasher hash.Hash
	if b.s.etagHash(_vfs) == fshash.MD5 && !fsys.Hashes().Contains(fshash.MD5) {
		md5Hasher = md5.New()
		input = io.TeeReader(input, md5Hasher)
	}

	f, err := _vfs.Create(tmpFp)
	if err != nil {
		cleanup()
		return result, err
	}

	n, err := io.Copy(f, input)
	if err == nil && size >= 0 && n != size {
		// The body ended cleanly but short of its declared size
		err = gofakes3.ErrIncompleteBody
	}
	if err != nil {
		// The upload from the client failed part way through - abort the
		// write so a streaming upload fails rather than committing a
		// truncated object.
		if aborter, ok := f.(interface{ CloseWithError(error) error }); ok {
			_ = aborter.CloseWithError(err)
		} else {
			_ = f.Close()
		}
		cleanup()
		return result, err
	}

	if err := f.Close(); err != nil {
		cleanup()
		return result, err
	}

	// Move the temporary object into place
	if tmpFp != fp {
		if err := b.commitObject(ctx, _vfs, tmpFp, fp); err != nil {
			cleanup()
			return result, err
		}
	}

	node, err := _vfs.Stat(fp)
	if err != nil {
		return result, err
	}

	om := objectMeta{meta: meta}
	if md5Hasher != nil {
		om.hash = md5Hasher.Sum(nil)
	}
	if err := b.tenant(ctx).storeObjectMeta(_vfs, fp, om); err != nil {
		return result, err
	}

	// gofakes3 returns the MD5 of the data as the ETag, so another
	// hash must be given to match what HeadObject returns.
	if b.s.etagHash(_vfs) != fshash.MD5 {
		result.ETag = quoteETag(b.objectHash(ctx, _vfs, fp, node))
	}
	return result, nil
}

// quoteETag returns hash as an ETag.
func quoteETag(hash []byte) string {
	return `"` + hex.EncodeToString(hash) + `"`
}

// commitObject moves the object written to tmpFp into place at fp,
// first checking the request's conditions on writing it.
//
// Moving objects into place through this server is serialised per
// object, so the check and the move are atomic against other writes
// through it, though not against changes made some other way.
func (b *s3Backend) commitObject(ctx context.Context, _vfs *vfs.VFS, tmpFp, fp string) error {
	unlock := b.commitLocks.lock(fs.ConfigString(_vfs.Fs()) + "\x00" + fp)
	defer unlock()
	if gofakes3.HasWriteConditions(ctx) {
		exists, etag := false, ""
		if node, err := _vfs.Stat(fp); err == nil && node.IsFile() {
			exists, etag = true, hex.EncodeToString(b.objectHash(ctx, _vfs, fp, node))
		}
		if err := gofakes3.CheckWriteConditions(ctx, exists, etag); err != nil {
			return err
		}
	}
	return _vfs.Rename(tmpFp, fp)
}

// objectHash returns the hash returned as the ETag of the object at fp.
func (b *s3Backend) objectHash(ctx context.Context, _vfs *vfs.VFS, fp string, node vfs.Node) []byte {
	if om, ok := b.tenant(ctx).getMeta(ctx, fp, node); ok && om.hash != nil {
		return om.hash
	}
	return getFileHashByte(node, b.s.etagHash(_vfs))
}

// DeleteMulti deletes multiple objects in a single request.
func (b *s3Backend) DeleteMulti(ctx context.Context, bucketName string, objects ...string) (result gofakes3.MultiDeleteResult, rerr error) {
	for _, object := range objects {
		if err := b.deleteObject(ctx, bucketName, object); err != nil {
			fs.Errorf("serve s3", "delete object failed: %v", err)
			result.Error = append(result.Error, gofakes3.ErrorResult{
				Code:    gofakes3.ErrInternal,
				Message: gofakes3.ErrInternal.Message(),
				Key:     object,
			})
		} else {
			result.Deleted = append(result.Deleted, gofakes3.ObjectID{
				Key: object,
			})
		}
	}

	return result, nil
}

// DeleteObject deletes the object with the given name.
func (b *s3Backend) DeleteObject(ctx context.Context, bucketName, objectName string) (result gofakes3.ObjectDeleteResult, rerr error) {
	return result, b.deleteObject(ctx, bucketName, objectName)
}

// deleteObject deletes the object from the filesystem.
func (b *s3Backend) deleteObject(ctx context.Context, bucketName, objectName string) error {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return err
	}
	_, err = _vfs.Stat(bucketName)
	if err != nil {
		return notFound(err, gofakes3.BucketNotFound(bucketName))
	}
	t := b.tenant(ctx)

	if fp, isMarker, err := bucketDirMarkerPath(bucketName, objectName); isMarker {
		if err != nil {
			return err
		}
		// Deleting a directory marker leaves the objects in its
		// directory, so the directory is only removed if empty.
		t.removeMeta(fp)
		if isEmptyDir(fp, _vfs) {
			if err := _vfs.Remove(fp); err != nil {
				return err
			}
			rmdirRecursive(fp, _vfs, t)
		} else if b.s.opt.DirectoryMarkers {
			// Otherwise it is removed with the last key below it
			t.meta.Add(fp, objectMeta{noDirMarker: true})
		}
		return nil
	}
	fp, err := bucketObjectPath(bucketName, objectName)
	if err != nil {
		return err
	}
	// A read only VFS refuses the delete below
	if useRemote(ctx, _vfs, fp) && !_vfs.Opt.ReadOnly {
		found, err := b.deleteRemoteObject(ctx, _vfs, t, fp)
		if err != nil || found || !missNeedsVFS(ctx, _vfs) {
			return err
		}
	}
	// S3 does not report an error when attempting to delete a key that does not exist, so
	// we need to skip IsNotExist errors.
	if err := _vfs.Remove(fp); err != nil && !os.IsNotExist(err) {
		return err
	}
	t.removeMeta(fp)

	// FIXME: unsafe operation
	rmdirRecursive(fp, _vfs, t)
	return nil
}

// deleteRemoteObject deletes the object at fp on the remote directly, as
// useRemote allows, and makes the VFS forget it.
//
// It returns whether the remote had the object. Deleting a key which
// does not exist is not an error.
func (b *s3Backend) deleteRemoteObject(ctx context.Context, _vfs *vfs.VFS, t *tenant, fp string) (found bool, err error) {
	o, err := _vfs.Fs().NewObject(ctx, fp)
	switch {
	case err == nil:
		found = true
		err = o.Remove(ctx)
		if errors.Is(err, fs.ErrorObjectNotFound) {
			err = nil
		}
	case errors.Is(err, fs.ErrorObjectNotFound), errors.Is(err, fs.ErrorIsDir), errors.Is(err, fs.ErrorNotAFile):
		return false, nil
	}
	if err != nil {
		return found, err
	}
	t.removeMeta(fp)
	b.forgetPath(_vfs, fp)

	if _vfs.Fs().Features().CanHaveEmptyDirectories {
		rmdirRecursive(fp, _vfs, t)
		return true, nil
	}
	// Without empty directories on the remote a directory went with its
	// last object. The VFS may still hold it, for example as a virtual
	// entry made by a PUT through this server, and would list it until
	// restarted. So remove each parent which the remote no longer has,
	// asking the remote with one page of its listing rather than letting
	// the VFS list the whole directory.
	for dir := path.Dir(fp); strings.ContainsAny(dir, "/\\"); dir = path.Dir(dir) {
		if t.hasDirMarker(dir) {
			return true, nil
		}
		empty, err := remoteDirEmpty(ctx, _vfs.Fs(), dir)
		if err != nil || !empty {
			return true, nil
		}
		if err := _vfs.Remove(dir); err != nil && !os.IsNotExist(err) {
			return true, nil
		}
		t.removeMeta(dir)
	}
	return true, nil
}

// errDirNotEmpty stops a listing at its first entry.
var errDirNotEmpty = errors.New("directory not empty")

// remoteDirEmpty returns whether dir has no entries on the remote f.
//
// With a paged listing it reads only the first page. Without one it
// lists the whole directory.
func remoteDirEmpty(ctx context.Context, f fs.Fs, dir string) (bool, error) {
	var err error
	if listP := f.Features().ListP; listP != nil {
		err = listP(ctx, dir, func(entries fs.DirEntries) error {
			if len(entries) > 0 {
				return errDirNotEmpty
			}
			return nil
		})
	} else {
		var entries fs.DirEntries
		entries, err = f.List(ctx, dir)
		if err == nil && len(entries) > 0 {
			err = errDirNotEmpty
		}
	}
	switch {
	case err == nil, errors.Is(err, fs.ErrorDirNotFound):
		return true, nil
	case errors.Is(err, errDirNotEmpty):
		return false, nil
	}
	return false, err
}

// CreateBucket creates a new bucket.
func (b *s3Backend) CreateBucket(ctx context.Context, name string) error {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return err
	}
	_, err = _vfs.Stat(name)
	if err != nil && err != vfs.ENOENT {
		return gofakes3.ErrInternal
	}

	if err == nil {
		return gofakes3.ErrBucketAlreadyExists
	}

	if err := _vfs.Mkdir(name, 0755); err != nil {
		return gofakes3.ErrInternal
	}
	return nil
}

// DeleteBucket deletes the bucket with the given name.
func (b *s3Backend) DeleteBucket(ctx context.Context, name string) error {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return err
	}
	_, err = _vfs.Stat(name)
	if err != nil {
		return notFound(err, gofakes3.BucketNotFound(name))
	}

	// The bucket may hold empty directories, which S3 clients can't
	// see, so is removed if it has nothing else.
	if err := removeEmptyTree(name, _vfs); err != nil {
		if errors.Is(err, errNotEmpty) {
			return gofakes3.ErrBucketNotEmpty
		}
		return err
	}
	b.removeDirMarkers(name)

	return nil
}

// BucketExists checks if the bucket exists.
func (b *s3Backend) BucketExists(ctx context.Context, name string) (exists bool, err error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return false, err
	}
	_, err = _vfs.Stat(name)
	if errors.Is(err, vfs.ENOENT) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	return true, nil
}

// CopyObject copy specified object from srcKey to dstKey.
func (b *s3Backend) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, meta map[string]string) (result gofakes3.CopyObjectResult, err error) {
	_vfs, err := b.s.getVFS(ctx)
	if err != nil {
		return result, err
	}
	fp, isMarker, err := bucketDirMarkerPath(srcBucket, srcKey)
	if !isMarker {
		fp, err = bucketObjectPath(srcBucket, srcKey)
	}
	if err != nil {
		return result, err
	}
	cStat, err := _vfs.Stat(fp)
	if err != nil {
		return result, notFound(err, gofakes3.KeyNotFound(srcKey))
	}
	if cStat.IsDir() != isMarker {
		return result, gofakes3.KeyNotFound(srcKey)
	}
	if srcBucket == dstBucket && srcKey == dstKey {
		if isMarker {
			// Directory markers have no metadata to replace
			return result, nil
		}
		// The data is unchanged, so its stored ETag and part sizes
		// still apply
		t := b.tenant(ctx)
		om, _ := t.getMeta(ctx, fp, cStat)
		om.meta = meta
		return result, t.storeObjectMeta(_vfs, fp, om)
	}

	c, err := b.GetObject(ctx, srcBucket, srcKey, nil)
	if err != nil {
		return
	}
	defer func() {
		_ = c.Contents.Close()
	}()

	// meta is the complete metadata of the copy. It keeps the source's
	// modification time unless the metadata sets one.
	if _, ok := meta["X-Amz-Meta-Mtime"]; !ok {
		meta["mtime"] = swift.TimeToFloatString(cStat.ModTime())
	}

	// PutObject rejects a body shorter than its declared size, so a copy
	// whose source is being overwritten as it is read - its stated size no
	// longer matching its readable bytes - fails with IncompleteBody rather
	// than storing a mixture.
	_, err = b.PutObject(ctx, dstBucket, dstKey, meta, c.Contents, c.Size)
	if err != nil {
		return
	}

	return gofakes3.CopyObjectResult{
		ETag:         quoteETag(c.Hash),
		LastModified: gofakes3.NewContentTime(cStat.ModTime()),
	}, nil
}
