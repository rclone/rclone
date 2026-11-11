// Package remotestorage provides an interface to servers speaking the
// remoteStorage protocol (draft-dejong-remotestorage), e.g. 5apps,
// armadietto or RSilo.
//
// The protocol is a stripped-down WebDAV: documents are read and written with
// GET/HEAD/PUT/DELETE, and a GET on a path ending in "/" returns a JSON-LD
// listing. Folders exist only while they contain documents, there is no
// copy/move, no checksum and no way to set a modification time.
package remotestorage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/remotestorage/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

const (
	minSleep      = 10 * time.Millisecond
	maxSleep      = 2 * time.Second
	decayConstant = 2
	defaultScope  = "*:rw" // the whole storage
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "remotestorage",
		Description: "remoteStorage (remotestorage.io)",
		NewFs:       NewFs,
		Config:      Config,
		Options: []fs.Option{{
			Name: "user_address",
			Help: `Your remoteStorage address, like alice@5apps.com.

rclone looks the account up with WebFinger and logs in with your web
browser. Leave blank to enter the storage root and a token by hand.`,
			Sensitive: true,
		}, {
			Name: "scope",
			Help: `OAuth scope to ask for when logging in.

"*:rw" gives access to the whole storage. A category scope such as
"documents:rw" limits rclone to documents/ (and public/documents/).`,
			Default:  defaultScope,
			Advanced: true,
		}, {
			Name: "storage_root",
			Help: `Storage root URL of the account.

Found with WebFinger when logging in. This is the "href" of the
remoteStorage link in the server's WebFinger response, e.g.
https://storage.5apps.com/alice or https://example.com/storage/alice.`,
			Advanced:  true,
			Sensitive: true,
		}, {
			Name:      "auth_url",
			Help:      "OAuth authorization endpoint, found with WebFinger when logging in.",
			Advanced:  true,
			Sensitive: true,
		}, {
			Name: "token",
			Help: `OAuth bearer token for the account.

Set by logging in. Its scope decides what the remote can reach.`,
			Advanced:  true,
			Sensitive: true,
		}, {
			Name: "conditional_writes",
			Help: `Use If-Match on overwrite and delete.

remoteStorage apps may change documents at any time. With this set, rclone
only overwrites or deletes a document if it is unchanged since rclone last
read its metadata; otherwise the operation fails with a conflict instead of
losing the app's write.`,
			Default:  true,
			Advanced: true,
		}, {
			Name: "vendor",
			Help: `Server software, to work around its known quirks.`,
			Examples: []fs.OptionExample{{
				Value: "other",
				Help:  "Spec-compliant server (5apps, RSilo and others)",
			}, {
				Value: "armadietto",
				Help:  "armadietto: folder listing keys come back percent-encoded",
			}},
			Default:  "other",
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			// Item names may contain anything except "/" and NUL and must not
			// be "." or ".." (draft-dejong-remotestorage §4). Listing keys are
			// JSON strings, so invalid UTF-8 must be encoded too.
			Default: encoder.Base | encoder.EncodeInvalidUtf8,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	UserAddress       string               `config:"user_address"`
	Scope             string               `config:"scope"`
	StorageRoot       string               `config:"storage_root"`
	AuthURL           string               `config:"auth_url"`
	Token             string               `config:"token"`
	ConditionalWrites bool                 `config:"conditional_writes"`
	Vendor            string               `config:"vendor"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote remoteStorage account
type Fs struct {
	name     string
	root     string // path under the storage root, no leading or trailing /
	opt      Options
	features *fs.Features
	endpoint string // storage root URL ending in /
	srv      *rest.Client
	pacer    *fs.Pacer

	encodedListingKeys bool // listing keys are percent-encoded (see armadiettoName)
}

// Object describes a remoteStorage document
type Object struct {
	fs          *Fs
	remote      string
	hasMetaData bool
	size        int64
	modTime     time.Time
	etag        string // unquoted
	mimeType    string
}

// ------------------------------------------------------------

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string { return f.name }

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string { return f.root }

// String converts this Fs to a string
func (f *Fs) String() string { return fmt.Sprintf("remoteStorage root '%s'", f.root) }

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features { return f.features }

// escapePath percent-encodes everything except unreserved characters and /.
//
// It encodes "~" too, which RFC 3986 leaves alone, because armadietto
// validates raw request paths against /^\/([a-z0-9%.\-_]+\/?)*$/i.
func escapePath(p string) string {
	return strings.ReplaceAll(rest.URLPathEscapeAll(p), "~", "%7E")
}

// lenientUnescape decodes valid %XX sequences for which shouldDecode returns
// true (all of them if shouldDecode is nil) and leaves any other % as is
func lenientUnescape(s string, shouldDecode func(byte) bool) string {
	unhex := func(c byte) (byte, bool) {
		switch {
		case '0' <= c && c <= '9':
			return c - '0', true
		case 'a' <= c && c <= 'f':
			return c - 'a' + 10, true
		case 'A' <= c && c <= 'F':
			return c - 'A' + 10, true
		}
		return 0, false
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if c := hi<<4 | lo; ok1 && ok2 && (shouldDecode == nil || shouldDecode(c)) {
				b.WriteByte(c)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isDecodeURIReserved reports whether JS decodeURI leaves c percent-encoded
func isDecodeURIReserved(c byte) bool { return strings.IndexByte(";/?:@&=+$,#", c) >= 0 }

// armadiettoName recovers the item name from an armadietto listing key.
// Folder keys are exactly what the client sent, so decode fully. Document
// keys went through decodeURI, so the only escapes left that it made are
// reserved characters; any other %XX is literal text in the name.
func armadiettoName(key string) string {
	if strings.HasSuffix(key, "/") {
		return lenientUnescape(key, nil)
	}
	return lenientUnescape(key, isDecodeURIReserved)
}

// filePath returns the escaped path of remote relative to the storage root
func (f *Fs) filePath(remote string) string {
	return escapePath(f.opt.Enc.FromStandardPath(path.Join(f.root, remote)))
}

// dirPath returns the escaped folder path of dir relative to the storage root,
// ending in / unless it is the storage root itself
func (f *Fs) dirPath(dir string) string {
	p := f.filePath(dir)
	if p != "" {
		p += "/"
	}
	return p
}

// dirURL returns the full URL of dir, ending in / like dirPath
func (f *Fs) dirURL(dir string) string { return f.endpoint + f.dirPath(dir) }

// filePath returns the escaped path of the document relative to the storage root
func (o *Object) filePath() string { return o.fs.filePath(o.remote) }

// retryErrorCodes is a slice of error codes that we will retry
var retryErrorCodes = []int{
	429, // Too Many Requests
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
	509, // Bandwidth Limit Exceeded
}

// shouldRetry returns a boolean as to whether this resp and err deserve to be
// retried. It returns the err as a convenience.
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	if resp != nil && (resp.StatusCode == 429 || resp.StatusCode == 503) {
		if secs, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && secs > 0 {
			return true, pacer.RetryAfterError(err, time.Duration(secs)*time.Second)
		}
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// errorHandler turns non-2xx responses into errors, explaining the ones a
// user can act on and marking those that retrying can't fix
func errorHandler(resp *http.Response) error {
	body, _ := rest.ReadBody(resp)
	e := &api.Error{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Message:    string(body),
	}
	if resp.Request != nil {
		e.Method = resp.Request.Method
		e.Path = resp.Request.URL.Path
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fserrors.NoRetryError(fmt.Errorf("token rejected: it has expired, was revoked, or doesn't cover this path (check the remote's scope); get a new one with \"rclone config reconnect\": %w", e))
	case http.StatusForbidden:
		return fserrors.NoRetryError(fmt.Errorf("path is outside the token's scope: %w", e))
	case http.StatusPreconditionFailed:
		return fserrors.NoRetryError(fmt.Errorf("document was changed on the server since it was read (conflict); re-run to pick up the new version, or set conditional_writes = false to overwrite: %w", e))
	case http.StatusRequestEntityTooLarge:
		return fserrors.NoRetryError(fmt.Errorf("document too large for this server: %w", e))
	case http.StatusInsufficientStorage:
		return fserrors.NoRetryError(fmt.Errorf("storage quota exceeded: %w", e))
	}
	return e
}

// statusCode returns the HTTP status of an error from errorHandler, else 0
func statusCode(err error) int {
	var e *api.Error
	if errors.As(err, &e) {
		return e.StatusCode
	}
	return 0
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	if opt.StorageRoot == "" || opt.Token == "" {
		return nil, errors.New("remote is not logged in (no storage_root or token): run \"rclone config reconnect " + name + ":\"")
	}
	u, err := url.Parse(opt.StorageRoot)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("storage_root %q must be an http(s) URL", opt.StorageRoot)
	}
	endpoint := strings.TrimSuffix(u.String(), "/") + "/"

	rootIsDir := strings.HasSuffix(root, "/")
	root = strings.Trim(root, "/")

	f := &Fs{
		name:     name,
		root:     root,
		opt:      *opt,
		endpoint: endpoint,
		srv:      rest.NewClient(fshttp.NewClient(ctx)).SetRoot(endpoint).SetErrorHandler(errorHandler),
		pacer:    fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))),
	}
	f.srv.SetHeader("Authorization", "Bearer "+opt.Token)
	f.setQuirks(opt.Vendor)
	f.features = (&fs.Features{
		ReadMimeType:  true,
		WriteMimeType: true,
	}).Fill(ctx, f)

	if root != "" && !rootIsDir {
		// Check to see if the root is actually an existing document
		dir, remote := dircache.SplitPath(root)
		f.root = dir
		_, err := f.NewObject(ctx, remote)
		if err != nil {
			// A document directly under the storage root is outside any
			// category scope (e.g. "photos:rw" for root "photos"), and servers
			// answer 401 (5apps) or 403 there, so treat that as "not a file".
			code := statusCode(err)
			if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) || code == http.StatusUnauthorized || code == http.StatusForbidden {
				f.root = root
				return f, nil
			}
			return nil, err
		}
		return f, fs.ErrorIsFile
	}
	return f, nil
}

// setQuirks adjusts the Fs for the server software named by the vendor option
func (f *Fs) setQuirks(vendor string) {
	switch vendor {
	case "armadietto":
		// It lists folder names as sent (percent-encoded) and document names
		// through JS decodeURI, which leaves reserved characters
		// (;/?:@&=+$,#) encoded
		f.encodedListingKeys = true
	}
}

// knownDirs holds the folders this process has made or seen, keyed by full
// URL so every Fs on the same account agrees.
//
// remoteStorage folders exist only while they contain documents, but rclone
// expects Mkdir'd folders to be removable with Rmdir and nonexistent ones to
// report an error.
var knownDirs = struct {
	sync.Mutex
	m map[string]struct{}
}{m: map[string]struct{}{}}

// markDir records dir, and with withParents its ancestors, as existing
func (f *Fs) markDir(dir string, withParents bool) {
	knownDirs.Lock()
	defer knownDirs.Unlock()
	for {
		knownDirs.m[f.dirURL(dir)] = struct{}{}
		if !withParents || dir == "" {
			return
		}
		dir, _ = dircache.SplitPath(dir)
	}
}

// forgetDir forgets dir and reports whether it was known
func (f *Fs) forgetDir(dir string) (known bool) {
	knownDirs.Lock()
	defer knownDirs.Unlock()
	key := f.dirURL(dir)
	_, known = knownDirs.m[key]
	delete(knownDirs.m, key)
	return known
}

// isKnownDir reports whether dir was made or seen by this process
func (f *Fs) isKnownDir(dir string) bool {
	knownDirs.Lock()
	defer knownDirs.Unlock()
	_, known := knownDirs.m[f.dirURL(dir)]
	return known
}

// isStorageRoot reports whether dir is the storage root, which always exists
func (f *Fs) isStorageRoot(dir string) bool { return f.root == "" && dir == "" }

// NewObject finds the Object at remote. If it can't be found it returns the
// error fs.ErrorObjectNotFound.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	o := &Object{fs: f, remote: remote}
	if err := o.readMetaData(ctx); err != nil {
		return nil, err
	}
	return o, nil
}

// readDir returns the listing of dir; a missing or empty folder is
// fs.ErrorDirNotFound because the protocol can't tell them apart
func (f *Fs) readDir(ctx context.Context, dir string) (*api.Listing, error) {
	opts := rest.Opts{
		Method:       "GET",
		Path:         f.dirPath(dir),
		ExtraHeaders: map[string]string{"Accept": "application/ld+json, application/json"},
	}
	var listing api.Listing
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		var err error
		resp, err = f.srv.CallJSON(ctx, &opts, nil, &listing)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		if statusCode(err) == http.StatusNotFound {
			return nil, fs.ErrorDirNotFound
		}
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
			return nil, fmt.Errorf("folder listing of %q is not a draft-02+ remoteStorage listing: %w", dir, err)
		}
		return nil, err
	}
	if listing.Items == nil {
		// before draft -02 a listing was a flat {name: etag} object
		return nil, fmt.Errorf("folder listing of %q is not a draft-02+ remoteStorage listing: it has no \"items\"", dir)
	}
	if len(listing.Items) == 0 {
		return nil, fs.ErrorDirNotFound
	}
	if f.encodedListingKeys {
		items := make(map[string]api.Item, len(listing.Items))
		for key, item := range listing.Items {
			items[armadiettoName(key)] = item
		}
		listing.Items = items
	}
	return &listing, nil
}

// List the objects and directories in dir into entries. The entries can be
// returned in any order but should be for a complete directory.
//
// dir should be "" to list the root, and should not have trailing slashes.
//
// This should return ErrorDirNotFound if the directory isn't found.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	listing, err := f.readDir(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) && (f.isStorageRoot(dir) || f.isKnownDir(dir)) {
		// an empty folder can't be told from a missing one, so only the storage
		// root and folders this process made or saw are taken to exist
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.markDir(dir, true)
	for key, item := range listing.Items {
		name, isDir := strings.CutSuffix(key, "/")
		if name == "" {
			continue
		}
		remote := path.Join(dir, f.opt.Enc.ToStandardName(name))
		if isDir {
			f.markDir(remote, false)
			entries = append(entries, fs.NewDir(remote, time.Time{}))
			continue
		}
		o := &Object{fs: f, remote: remote}
		o.setMetaData(&item)
		entries = append(entries, o)
	}
	return entries, nil
}

// Put the object. Ancestor folders are created implicitly by the server.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o := &Object{fs: f, remote: src.Remote()}
	return o, o.upload(ctx, in, src, options...)
}

// PutStream uploads an object of indeterminate size (chunked transfer
// encoding, which servers MUST support per §4)
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

// Mkdir records dir as existing: folders can't exist empty on the server and
// appear once a document is written below them
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	f.markDir(dir, true)
	return nil
}

// Rmdir removes an empty directory. It is an error if it contains documents,
// or if it neither exists on the server nor was made/seen by this process.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	_, err := f.readDir(ctx, dir)
	if err == nil {
		return fs.ErrorDirectoryNotEmpty
	}
	if !errors.Is(err, fs.ErrorDirNotFound) {
		return err
	}
	if !f.forgetDir(dir) && !f.isStorageRoot(dir) {
		return fs.ErrorDirNotFound
	}
	return nil
}

// Precision of the remote: modification times can't be set
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Copy src to this remote using server-side copy operations.
//
// The protocol has no copy, so this always returns fs.ErrorCantCopy and
// rclone copies by download and upload instead. It exists because rclone's
// VFS won't rename files (mount) on a backend with neither Copy nor Move.
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	return nil, fs.ErrorCantCopy
}

// Hashes returns the supported hash types: ETags are opaque, not checksums
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// ------------------------------------------------------------

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info { return o.fs }

// String returns a description of the Object
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string { return o.remote }

// Hash is unsupported: the protocol has no checksums
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// Size returns the size of an object in bytes
func (o *Object) Size() int64 { return o.size }

// unquoteETag strips the quotes and any weak prefix from an ETag
func unquoteETag(etag string) string {
	return strings.Trim(strings.TrimPrefix(strings.TrimSpace(etag), "W/"), `"`)
}

// setMetaData sets the metadata from info: a folder listing item, or the
// same made from the headers of a HEAD response. A missing or unparsable
// Last-Modified leaves the modtime unknown.
func (o *Object) setMetaData(info *api.Item) {
	o.hasMetaData = true
	o.etag = unquoteETag(info.ETag)
	o.mimeType = info.ContentType
	o.size = -1
	if info.ContentLength != nil {
		o.size = *info.ContentLength
	}
	o.modTime = time.Time{}
	if t, err := http.ParseTime(info.LastModified); err == nil {
		o.modTime = t
	}
}

// readMetaData fetches the document's metadata with HEAD, falling back to
// the parent listing for servers without HEAD (it is only a SHOULD) or whose
// HEAD has no Content-Length (armadietto before 2026-12)
func (o *Object) readMetaData(ctx context.Context) error {
	if o.hasMetaData {
		return nil
	}
	opts := rest.Opts{Method: "HEAD", Path: o.filePath(), NoResponse: true}
	var resp *http.Response
	err := o.fs.pacer.Call(func() (bool, error) {
		var err error
		resp, err = o.fs.srv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	switch code := statusCode(err); {
	case err == nil && resp.ContentLength >= 0:
		o.setMetaData(&api.Item{
			ETag:          resp.Header.Get("ETag"),
			ContentType:   resp.Header.Get("Content-Type"),
			ContentLength: &resp.ContentLength,
			LastModified:  resp.Header.Get("Last-Modified"),
		})
		return nil
	case code == http.StatusNotFound || code == http.StatusConflict:
		// 409: an ancestor of the path is a document, so nothing can be here
		return fs.ErrorObjectNotFound
	case err != nil && code != http.StatusMethodNotAllowed && code != http.StatusNotImplemented:
		return err
	}
	return o.readMetaDataFromParent(ctx)
}

// readMetaDataFromParent finds the document in its parent folder's listing
func (o *Object) readMetaDataFromParent(ctx context.Context) error {
	dir, leaf := dircache.SplitPath(o.remote)
	listing, err := o.fs.readDir(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return fs.ErrorObjectNotFound
	}
	if err != nil {
		return err
	}
	name := o.fs.opt.Enc.FromStandardName(leaf)
	if item, ok := listing.Items[name]; ok {
		o.setMetaData(&item)
		return nil
	}
	if _, ok := listing.Items[name+"/"]; ok {
		return fs.ErrorIsDir
	}
	return fs.ErrorObjectNotFound
}

// ModTime returns the server's Last-Modified (its upload time) when it sends
// one, which drafts before -11 don't; otherwise --default-time
func (o *Object) ModTime(ctx context.Context) time.Time {
	if o.modTime.IsZero() {
		return time.Time(fs.GetConfig(ctx).DefaultTime)
	}
	return o.modTime
}

// SetModTime is not possible in the protocol
func (o *Object) SetModTime(ctx context.Context, modTime time.Time) error {
	return fs.ErrorCantSetModTime
}

// Storable returns whether this object is storable
func (o *Object) Storable() bool { return true }

// MimeType returns the document's Content-Type
func (o *Object) MimeType(ctx context.Context) string { return o.mimeType }

// Open an object for read. Range support is only a MAY, so a server which
// ignores the Range header has the unwanted bytes discarded here.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	fs.FixRangeOption(options, o.size)
	opts := rest.Opts{Method: "GET", Path: o.filePath(), Options: options}
	var resp *http.Response
	var rangeErr error
	err := o.fs.pacer.Call(func() (bool, error) {
		var err error
		resp, err = o.fs.srv.Call(ctx, &opts)
		if err == nil {
			rangeErr = rest.CheckContentRange(resp, options, o.size)
			if rangeErr != nil && !errors.Is(rangeErr, fs.ErrorRangeIgnored) {
				_ = resp.Body.Close()
				return true, fserrors.RetryError(rangeErr)
			}
		}
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		if statusCode(err) == http.StatusNotFound {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if rangeErr == nil {
		return resp.Body, nil
	}
	// The server sent the whole document: skip to offset and stop after limit
	size := o.size
	if size < 0 {
		size = resp.ContentLength
	}
	var offset, limit int64 = 0, -1
	for _, option := range options {
		switch x := option.(type) {
		case *fs.RangeOption:
			if x.Start < 0 && size < 0 {
				// counts from an end which only reading to it would find
				_ = resp.Body.Close()
				return nil, rangeErr
			}
			offset, limit = x.Decode(size)
		case *fs.SeekOption:
			offset, limit = x.Offset, -1
		}
	}
	if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("skipping to offset %d: %w", offset, err)
	}
	if limit >= 0 {
		return readers.NewLimitedReadCloser(resp.Body, limit), nil
	}
	return resp.Body, nil
}

// conditionalHeaders returns If-Match for the last known ETag, if enabled
func (o *Object) conditionalHeaders() map[string]string {
	if !o.fs.opt.ConditionalWrites || o.etag == "" {
		return nil
	}
	return map[string]string{"If-Match": `"` + o.etag + `"`}
}

// uploadContentType is the type to upload src with: its own if it has a real
// one, else the document's current type (apps rely on it, and the name is
// unchanged so guessing from it can't do better), else a guess from the name.
// application/octet-stream doesn't count as real: an editor's temp file
// renamed over the document gets it as a guess.
func (o *Object) uploadContentType(ctx context.Context, src fs.ObjectInfo) (string, error) {
	if do, ok := src.(fs.MimeTyper); ok {
		if t := do.MimeType(ctx); t != "" && t != "application/octet-stream" {
			return t, nil
		}
	}
	mimeType := o.mimeType
	if !o.hasMetaData {
		// A Put may still land on a document (rcat, --no-check-dest, the VFS
		// uploading a temp file renamed over one), so look for a type to keep
		existing := &Object{fs: o.fs, remote: o.remote}
		err := existing.readMetaData(ctx)
		if err != nil && !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorIsDir) {
			// a document may be there, and a guess would replace its type
			return "", err
		}
		mimeType = existing.mimeType
		// and overwrite only the version just seen
		o.etag = existing.etag
	}
	if mimeType != "" {
		return mimeType, nil
	}
	return fs.MimeTypeFromName(src.Remote()), nil
}

// upload sends the document with PUT, then reads back its metadata
func (o *Object) upload(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	contentType, err := o.uploadContentType(ctx, src)
	if err != nil {
		return err
	}
	opts := rest.Opts{
		Method:       "PUT",
		Path:         o.filePath(),
		Body:         in,
		ContentType:  contentType,
		ExtraHeaders: o.conditionalHeaders(),
		Options:      options,
		NoResponse:   true,
	}
	if size := src.Size(); size >= 0 {
		opts.ContentLength = &size
	}
	var resp *http.Response
	err = o.fs.pacer.CallNoRetry(func() (bool, error) {
		var err error
		resp, err = o.fs.srv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return err
	}
	// Re-read so size and Last-Modified are the server's, but keep the ETag
	// the PUT returned: the read could see an app's write made since
	etag := resp.Header.Get("ETag")
	o.hasMetaData = false
	err = o.readMetaData(ctx)
	if etag != "" {
		o.etag = unquoteETag(etag)
	}
	return err
}

// Update the object with the contents of the io.Reader
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	return o.upload(ctx, in, src, options...)
}

// Remove an object
func (o *Object) Remove(ctx context.Context) error {
	opts := rest.Opts{
		Method:       "DELETE",
		Path:         o.filePath(),
		ExtraHeaders: o.conditionalHeaders(),
		NoResponse:   true,
	}
	tries := 0
	err := o.fs.pacer.Call(func() (bool, error) {
		tries++
		resp, err := o.fs.srv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	switch statusCode(err) {
	case http.StatusNotFound:
	case http.StatusPreconditionFailed:
		// Servers answer If-Match on a missing document with 412 too, so
		// look whether it is a conflict or the document has gone
		existing := &Object{fs: o.fs, remote: o.remote}
		if !errors.Is(existing.readMetaData(ctx), fs.ErrorObjectNotFound) {
			return err
		}
	default:
		return err
	}
	if tries > 1 {
		// an earlier try deleted it but its response was lost
		return nil
	}
	return fs.ErrorObjectNotFound
}

// Check the interfaces are satisfied
var (
	_ fs.Fs          = (*Fs)(nil)
	_ fs.PutStreamer = (*Fs)(nil)
	_ fs.Copier      = (*Fs)(nil)
	_ fs.Object      = (*Object)(nil)
	_ fs.MimeTyper   = (*Object)(nil)
)
