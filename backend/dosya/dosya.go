// Package dosya provides an interface to the dosya.dev cloud storage system.
package dosya

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/errcount"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const (
	rootID         = "root"
	defaultBaseURL = "https://api.dosya.dev"
	minSleep       = 100 * time.Millisecond // after an error, there is no delay before that
	maxSleep       = 5 * time.Second
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "dosya",
		Description: "dosya.dev",
		NewFs:       NewFs,
		MetadataInfo: &fs.MetadataInfo{
			Help: `The creation and modification time of files are supported.`,
			System: map[string]fs.MetadataHelp{
				"btime": {
					Help:    "Time of file birth (creation), with a resolution of 1 second",
					Type:    "RFC 3339",
					Example: "2006-01-02T15:04:05Z",
				},
				"mtime": {
					Help:    "Time of last modification, with a resolution of 1 second",
					Type:    "RFC 3339",
					Example: "2006-01-02T15:04:05Z",
				},
				"content-type": {
					Help:     "MIME type, which the server gets from the file name",
					Type:     "string",
					Example:  "text/plain",
					ReadOnly: true,
				},
			},
		},
		Options: []fs.Option{{
			Help:      "Your API Key, get it from https://dosya.dev/profile under \"API keys\".",
			Name:      "api_key",
			Sensitive: true,
			Required:  true,
		}, {
			Name: "workspace_id",
			Help: `Your workspace ID.

Leave this blank to use the one workspace the API key can reach, which
is what a key restricted to a single workspace does. If the key can
reach several, rclone will refuse and list their IDs for you to choose
from.`,
		}, {
			Help:     "API base URL.",
			Name:     "api_url",
			Default:  defaultBaseURL,
			Advanced: true,
		}, {
			Name: "upload_concurrency",
			Help: `Concurrency for multipart uploads.

This is the number of parts of the same file that are uploaded
concurrently. They are held in memory for that, so this takes up to
` + "`--transfers`" + ` times this many parts. The server decides on their size,
which is 10 MiB for files up to 100 GB.

Files of at least ` + "`--multi-thread-cutoff`" + ` are not held in memory. Of
those ` + "`--transfers`" + ` times this many parts are uploaded concurrently
even if there is only one file.

If you are uploading small numbers of large files over high-speed links
and these uploads do not fully utilize your bandwidth, then increasing
this may help to speed up the transfers.`,
			Default:  4,
			Advanced: true,
		}, {
			Name: "upload_cutoff",
			Help: `Cutoff for switching to multipart upload.

Files up to this size are uploaded in a single request, which is quicker
for small files. They are held in memory while they are uploaded, so that
the request can be retried.

The maximum is 50 MiB and larger values are treated as that. For files of
unknown size it is 10 MiB.`,
			Default:  defaultUploadCutoff,
			Advanced: true,
		}, {
			Name: "read_ahead",
			Help: `Memory to use for reading ahead when downloading.

This makes downloads quicker by getting more than one piece of a file and
the files that are going to be next before they are needed. It takes up to
4 connections for each of ` + "`--transfers`" + ` and ` + "`--checkers`" + `.

Files are read ahead while they are being downloaded in the order they are
listed. One that has been read ahead but isn't downloaded after all, for
example because rclone was stopped, still counts as a download on dosya.dev.
There are never more of those than were downloaded before.

Set this to 0 to read nothing ahead. That is also so with
` + "`--max-buffer-memory`" + `.`,
			Default:  fs.SizeSuffix(128 * 1024 * 1024),
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: (encoder.Display |
				encoder.EncodeBackSlash |
				encoder.EncodeSingleQuote |
				encoder.EncodeDoubleQuote |
				encoder.EncodeLtGt |
				encoder.EncodeCtl |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace |
				encoder.EncodeInvalidUtf8),
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	APIKey            string               `config:"api_key"`
	WorkspaceID       string               `config:"workspace_id"`
	APIURL            string               `config:"api_url"`
	UploadConcurrency int                  `config:"upload_concurrency"`
	UploadCutoff      fs.SizeSuffix        `config:"upload_cutoff"`
	ReadAhead         fs.SizeSuffix        `config:"read_ahead"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote dosya.dev filesystem
type Fs struct {
	name     string
	root     string
	opt      Options
	features *fs.Features
	rest     *rest.Client
	pacer    *fs.Pacer
	// The same for reading from the storage, which has its own limits. This
	// client gives up if there is no answer for a while.
	storage      *rest.Client
	storagePacer *fs.Pacer

	dirCache *dircache.DirCache
	// Held for reading from finding the root until the directory cache has
	// been looked at, as the paths in that start at the root of the workspace
	// while this isn't known
	rootMu *sync.RWMutex
	// Listings which came with the answer to something else
	listings *listings
	// Folders being made, so files going to the same one wait for it
	making *singleflight.Group
	// Links being made, so the requests for the same file share one
	signing *singleflight.Group
	// Reads files before they are asked for
	ahead *readAhead
	// Takes one for each part being uploaded
	parts chan struct{}
}

// Object represents a dosya.dev file
type Object struct {
	fs     *Fs
	remote string
	file   api.FileItem
	link   *link // the last one for reading it, protected by readAhead.mu
}

// findWorkspace fills in the workspace ID when the config leaves it blank.
//
// The ID is not shown anywhere in the dosya.dev web interface, so requiring
// it meant asking people to find it in a developer console. A key restricted
// to one workspace can only mean that one, and an account with a single
// workspace has only one possible answer; anything else genuinely has to be
// chosen, so list the choices in the error.
func (f *Fs) findWorkspace(ctx context.Context) error {
	workspaces, err := f.listWorkspaces(ctx)
	if err != nil {
		return err
	}
	switch len(workspaces) {
	case 0:
		return errors.New("no workspaces found for this API key")
	case 1:
		f.opt.WorkspaceID = workspaces[0].ID
		fs.Debugf(f, "Using workspace %q (%s)", workspaces[0].Name, workspaces[0].ID)
		return nil
	}
	var choices strings.Builder
	for _, w := range workspaces {
		_, _ = fmt.Fprintf(&choices, "\n    %s (%s)", w.ID, w.Name)
	}
	return fmt.Errorf("this API key can reach %d workspaces, so workspace_id must be set to one of:%s",
		len(workspaces), choices.String())
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (pathIDOut string, found bool, err error) {
	id, ok := f.listings.takeFolder(pathID, leaf)
	if !ok {
		_, err = f.getTree(ctx, pathID, []string{leaf}, depthNone, 0)
		if err != nil && !errors.Is(err, errMissing) && !errors.Is(err, errNoTree) {
			return "", false, err
		}
		id, ok = f.listings.takeFolder(pathID, leaf)
	}
	if ok {
		return id, id != "", nil
	}
	listing, err := f.listFolder(ctx, pathID)
	if err != nil {
		return "", false, err
	}
	for _, folder := range listing.Folders {
		if f.opt.Enc.ToStandardName(folder.Name) == leaf {
			return folder.ID, true, nil
		}
	}
	return "", false, nil
}

// CreateDir makes a directory with pathID as parent and name leaf
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (newID string, err error) {
	defer f.listings.wrote(pathID)
	name, err := f.encodeName(leaf)
	if err != nil {
		return "", err
	}
	resp, err := f.createFolder(ctx, name, pathID)
	if err != nil {
		return "", err
	}
	return resp.Folder.ID, nil
}

// The most a folder path can be, in the UTF-16 code units the server counts
// it in, of which there are never more than bytes
const maxFolderPath = 500

// makePath makes the folders names, each in the one before and the first in
// the folder parentID, and notes their IDs for FindLeaf.
//
// It stops at a name that may be there already under another spelling, which
// takes a look at the folder it is in.
func (f *Fs) makePath(ctx context.Context, parentID string, names []string) error {
	for len(names) > 0 {
		n, size := 0, 0
		for n < len(names) && f.exactName(names[n]) && (n == 0 || size+1+len(names[n]) <= maxFolderPath) {
			size += 1 + len(names[n])
			n++
		}
		if n == 0 {
			return nil
		}
		resp, err := f.createFolder(ctx, strings.Join(names[:n], "/"), parentID)
		f.listings.wrote(parentID)
		if err != nil {
			return err
		}
		// Follow the IDs back from the last folder. The answer has the
		// parent of that and of all those which weren't there before.
		id, parent := resp.Folder.ID, resp.Folder.ParentID
		for i := n - 1; i >= 0; i-- {
			in := parentID
			if i > 0 {
				if parent == nil {
					break
				}
				in = *parent
			}
			f.listings.wrote(in)
			f.listings.noteFolder(in, names[i], id)
			id, parent = in, nil
			for _, folder := range resp.CreatedFolders {
				if folder.ID == id {
					parent = folder.ParentID
				}
			}
		}
		parentID = resp.Folder.ID
		names = names[n:]
	}
	return nil
}

// ensureDir finds the ID of dir, making it if it isn't there.
//
// The directory cache makes one path at a time, a folder at a time, and looks
// for each folder first. The server finds or makes all of a path in one
// request, so have it do that for the part that isn't in the cache. The
// directory cache then finds the IDs without asking, or else does it its way.
func (f *Fs) ensureDir(ctx context.Context, dir string) (dirID string, err error) {
	err = f.again(func() (err error) {
		dirID, err = f.makeDir(ctx, dir)
		return err
	})
	return dirID, err
}

// makeDir does ensureDir with what is in the directory cache
func (f *Fs) makeDir(ctx context.Context, dir string) (dirID string, err error) {
	if !f.dirCache.FoundRoot() {
		_, err = makeOnce(ctx, f.making, "/", func(ctx context.Context) (string, error) {
			if missing := f.listings.missing.Swap(nil); missing != nil && time.Since(missing.at) <= f.listings.keep && !f.dirCache.FoundRoot() {
				if err := f.makePath(ctx, missing.dirID, missing.names); err != nil {
					return "", err
				}
			}
			return "", f.dirCache.FindRoot(ctx, true)
		})
		if err != nil {
			return "", err
		}
	}
	dirID, names, err := f.nearest(ctx, dir, true)
	if err != nil || len(names) == 0 {
		return dirID, err
	}
	return makeOnce(ctx, f.making, dir, func(ctx context.Context) (string, error) {
		dirID, names, err := f.nearest(ctx, dir, true)
		if err != nil {
			return "", err
		}
		if err = f.makePath(ctx, dirID, names); err != nil {
			return "", err
		}
		return f.dirCache.FindDir(ctx, dir, true)
	})
}

// makeOnce calls fn once for all those who want key at the same time
func makeOnce[T any](ctx context.Context, group *singleflight.Group, key string, fn func(ctx context.Context) (T, error)) (out T, err error) {
	made := group.DoChan(key, func() (any, error) {
		return fn(context.WithoutCancel(ctx))
	})
	select {
	case r := <-made:
		if r.Err != nil {
			return out, r.Err
		}
		return r.Val.(T), nil
	case <-ctx.Done():
		return out, ctx.Err()
	}
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String returns a description of the FS
func (f *Fs) String() string {
	return fmt.Sprintf("dosya.dev root '%s'", f.root)
}

// Precision of the ModTimes in this Fs
func (f *Fs) Precision() time.Duration {
	// Modification times are stored and returned to the second (the API
	// keeps them as Unix seconds, sent on upload via the source-mtime header).
	return time.Second
}

// Hashes returns the supported hash types of the filesystem
func (f *Fs) Hashes() hash.Set {
	// The server computes this for every file (see Object.Hash)
	return hash.NewHashSet(hash.SHA256)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

func newPacer(ctx context.Context) *fs.Pacer {
	return fs.NewPacer(ctx, pacer.NewS3(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(0)))
}

// NewFs makes a new Fs object from the path
func NewFs(ctx context.Context, name string, root string, config configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	err := configstruct.Set(config, opt)
	if err != nil {
		return nil, err
	}

	root = strings.Trim(root, "/")

	f := &Fs{
		name:         name,
		root:         root,
		opt:          *opt,
		pacer:        newPacer(ctx),
		storagePacer: newPacer(ctx),
		listings:     newListings(),
		rootMu:       new(sync.RWMutex),
		making:       new(singleflight.Group),
		signing:      new(singleflight.Group),
		parts:        make(chan struct{}, max(opt.UploadConcurrency, 1)*max(fs.GetConfig(ctx).Transfers, 1)),
	}

	// No DuplicateFiles: an upload that names no existing file but whose
	// (workspace, folder, name) is already taken becomes a new VERSION of
	// that file rather than a second row, so a name is unique within a
	// folder and the same upload twice returns the same file id.
	f.features = (&fs.Features{
		CaseInsensitive:         false,
		CanHaveEmptyDirectories: true,
		ReadMimeType:            true,
		ReadMetadata:            true,
		WriteMetadata:           true,
		FilterAware:             true,
		ChunkWriterDoesntSeek:   true,
	}).Fill(ctx, f)

	client := fshttp.NewClient(ctx)
	f.rest = rest.NewClient(client).SetRoot(strings.TrimSuffix(opt.APIURL, "/")).SetErrorHandler(errorHandler)
	f.rest.SetHeader("Authorization", "Bearer "+f.opt.APIKey)
	f.storage = rest.NewClient(fshttp.NewClientCustom(ctx, func(t *http.Transport) {
		t.ResponseHeaderTimeout = answerTimeout
		// Keep the connections for reading ahead
		t.MaxIdleConnsPerHost = max(t.MaxIdleConnsPerHost, storageRequests(ctx))
		t.MaxIdleConns = max(t.MaxIdleConns, 2*t.MaxIdleConnsPerHost)
	})).SetErrorHandler(errorHandler)
	f.ahead = newReadAhead(ctx, f)

	if f.opt.WorkspaceID == "" {
		err = f.findWorkspace(ctx)
		if err != nil {
			return nil, err
		}
	}

	f.dirCache = dircache.New(root, rootID, f)

	if root != "" {
		// Get the root along with its ID, which is then noted for
		// FindRoot. If it isn't there then ask again when it is needed,
		// as something else may have made it by then.
		t, err := f.holdTree(ctx, rootID, strings.Split(root, "/"), depthOne, treeRootMaxFiles)
		var missing *missingPath
		switch {
		case errors.As(err, &missing):
			f.listings.missing.Store(missing)
			f.listings.forgetMissing()
			return f, nil
		case errors.Is(err, errNoTree):
		case hasStatus(err, http.StatusForbidden):
			// It may be there even if it can't be listed
		case err != nil:
			return nil, err
		case t.isFile():
			// Make the Fs of the folder it is in
			newRoot, leaf := dircache.SplitPath(root)
			f.root = newRoot
			f.dirCache = dircache.New(newRoot, rootID, f)
			if err := f.dirCache.FindRoot(ctx, false); err != nil {
				return nil, err
			}
			dirID, _ := f.dirCache.Get("")
			f.listings.noteFile(dirID, leaf, t.file(0))
			return f, fs.ErrorIsFile
		}
	}

	// Find the current root
	err = f.dirCache.FindRoot(ctx, false)
	if err != nil {
		// Assume it is a file
		newRoot, remote := dircache.SplitPath(root)
		tempF := *f
		tempF.dirCache = dircache.New(newRoot, rootID, &tempF)
		tempF.root = newRoot
		// Make new Fs which is the parent
		err = tempF.dirCache.FindRoot(ctx, false)
		if err != nil {
			// No root so return old f
			return f, nil
		}
		_, err := tempF.NewObject(ctx, remote)
		if err != nil {
			if err == fs.ErrorObjectNotFound {
				// File doesn't exist so return old f
				return f, nil
			}
			return nil, err
		}
		f.features.Fill(ctx, &tempF)
		f.dirCache = tempF.dirCache
		f.root = tempF.root
		return f, fs.ErrorIsFile
	}
	return f, nil
}

// List the objects and directories in dir into entries
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	err = f.again(func() error {
		since := f.listings.flushed.Load()
		listing, err := f.findListing(ctx, dir)
		if err != nil {
			return err
		}
		entries = f.entries(ctx, dir, listing, since)
		return nil
	})
	return entries, err
}

// entries turns the listing of dir into entries. since is what
// listings.flushed was before it was asked for.
func (f *Fs) entries(ctx context.Context, dir string, listing *api.ListResponse, since int64) (entries fs.DirEntries) {
	for _, folder := range listing.Folders {
		folderName := f.opt.Enc.ToStandardName(folder.Name)
		fullPath := getRemote(dir, folderName)
		modTime := time.Unix(int64(folder.CreatedAt), 0)
		d := fs.NewDir(fullPath, modTime).SetID(folder.ID)
		entries = append(entries, d)
		f.putDir(fullPath, folder.ID, since)
	}
	objects := make([]*Object, 0, len(listing.Files))
	for _, file := range listing.Files {
		fileName := f.opt.Enc.ToStandardName(file.Name)
		remote := getRemote(dir, fileName)
		o := &Object{
			fs:     f,
			remote: remote,
			file:   file,
		}
		entries = append(entries, o)
		objects = append(objects, o)
	}
	f.ahead.note(ctx, dir, objects)
	return entries
}

// NewObject finds the Object at remote
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	var file api.FileItem
	err := f.again(func() (err error) {
		file, err = f.findFile(ctx, remote)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Object{
		fs:     f,
		remote: remote,
		file:   file,
	}, nil
}

// again calls fn, and once more if something that it went by isn't there.
//
// That comes from a directory cache which is out of date. There may be another
// folder in place of the one it has the ID of by now, so everything is found
// again before that. If that doesn't help then the error is not that the
// directory wasn't found, as that is taken for an empty one.
func (f *Fs) again(fn func() error) error {
	err := fn()
	if hasStatus(err, http.StatusNotFound) {
		f.flushDir("")
		err = fn()
	}
	return err
}

// flushDir has the folder dir and what is in it found again, and the root too
// if dir is ""
func (f *Fs) flushDir(dir string) {
	f.rootMu.Lock()
	defer f.rootMu.Unlock()
	// In this order, see putDir
	f.listings.forget()
	f.dirCache.FlushDir(dir)
}

// Put uploads a new file
//
// No existence check first: the server makes an upload whose
// (workspace, folder, name) is already taken a new VERSION of that file
// and answers with the same file id (see NewFs), so uploading straight away
// behaves exactly as Update would, without listing the folder for every
// file. rclone's callers (operations.Copy, sync) have already looked the
// destination up and call Update themselves when it exists.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.put(ctx, in, src.Size(), src, options...)
}

// PutStream uploads a new file of unknown size
//
// rclone can't try again with it. So if the folder isn't there any more, that
// is found again before the file is read, or while all of it is in memory.
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (o fs.Object, err error) {
	hold := max(min(f.uploadCutoff(ctx), int64(streamStart)), 0)
	if fs.GetConfig(ctx).MaxBufferMemory > 0 {
		hold = 0 // the parts may need all of it
	}
	var start bytes.Buffer
	size, err := io.CopyN(&start, in, hold+1)
	if err == io.EOF {
		err = f.again(func() (err error) {
			o, err = f.put(ctx, bytes.NewReader(start.Bytes()), size, src, options...)
			return err
		})
		return o, err
	} else if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	w, err := multipart.UploadMultipart(ctx, src, io.MultiReader(&start, in), multipart.UploadMultipartOptions{Open: opener{f}, OpenOptions: options})
	if err != nil {
		return nil, err
	}
	chunks := w.(*chunkWriter)
	return chunks.to.object(chunks.uploaded), nil
}

// put uploads size bytes of in as a new file, which is src
func (f *Fs) put(ctx context.Context, in io.Reader, size int64, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	to, err := f.newTarget(ctx, src, src.Remote(), options)
	if err != nil {
		return nil, err
	}
	defer f.listings.wrote(to.dirID)
	if to.fileID, err = f.otherSpelling(ctx, to); err != nil {
		return nil, f.retryIfGone(err)
	}
	resp, err := f.uploadFile(ctx, in, size, src, to)
	if err != nil {
		return nil, f.retryIfGone(err)
	}
	return to.object(resp), nil
}

// retryIfGone has the upload that failed with err tried again if the folder, or
// the file to replace, isn't there any more
func (f *Fs) retryIfGone(err error) error {
	if hasStatus(err, http.StatusNotFound) {
		f.flushDir("")
		return fserrors.RetryError(err)
	}
	return err
}

// fileFromUpload builds the FileItem for the object an upload just created.
// The response has the time of the upload only, so the times are taken from
// what was sent, which is what the server stored. The SHA-256 comes straight
// from the response (empty for a multipart upload, see Object.Hash).
func fileFromUpload(resp *api.UploadCompleteResponse, times fileTimes) api.FileItem {
	createdAt, updatedAt := resp.File.CreatedAt, resp.File.CreatedAt
	if !times.modified.IsZero() {
		updatedAt = float64(times.modified.Unix())
	}
	if !times.created.IsZero() {
		createdAt = float64(times.created.Unix())
	}
	return api.FileItem{
		ID:          resp.File.ID,
		Name:        resp.File.Name,
		SizeBytes:   resp.File.SizeBytes,
		MimeType:    resp.File.MimeType,
		Extension:   resp.File.Extension,
		Region:      resp.File.Region,
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		ContentHash: resp.File.ContentHash,
	}
}

// Mkdir makes the directory (container, bucket)
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	if dir != "" {
		// It may be gone, and asking for it takes as long as making it
		f.dirCache.FlushDir(dir)
	}
	_, err := f.ensureDir(ctx, dir)
	return err
}

// Rmdir removes the directory (container, bucket) if empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	// The server checks emptiness itself (?if_empty=1) and answers
	// fs.ErrorDirectoryNotEmpty's 409 without a separate listing call.
	return f.removeDir(ctx, dir, true)
}

// removeDir removes the folder dir, if it is empty or with all that is in it
func (f *Fs) removeDir(ctx context.Context, dir string, ifEmpty bool) error {
	return f.again(func() error {
		directoryID, err := f.dirCache.FindDir(ctx, dir, false)
		if err != nil {
			return err
		}
		if directoryID == rootID {
			return errors.New("can't purge root directory")
		}
		err = f.removeFolder(ctx, directoryID, ifEmpty)
		if err != fs.ErrorDirectoryNotEmpty {
			f.flushDir(dir)
		}
		return err
	})
}

// hasTimes returns whether the object was created at the time to store it
// with, which can only be set by uploading it, and modified at that
func (o *Object) hasTimes(ctx context.Context, times fileTimes) (created, modified bool) {
	created = times.created.IsZero() || times.created.Unix() == int64(o.file.CreatedAt)
	return created, times.modified.Unix() == o.ModTime(ctx).Unix()
}

// Move src to this remote using server-side move operations
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote type")
		return nil, fs.ErrorCantMove
	}
	times, err := f.timesOf(ctx, src, fs.MetadataAsOpenOptions(ctx))
	if err != nil {
		return nil, err
	}
	created, modified := srcObj.hasTimes(ctx, times)
	if created && !modified {
		// Before the move, as src has to be there if this can't be done
		err = srcObj.SetModTime(ctx, times.modified)
	}
	if !created || err == fs.ErrorCantSetModTime {
		fs.Debugf(src, "Can't move - can't set metadata")
		return nil, fs.ErrorCantMove
	} else if err != nil {
		return nil, err
	}

	dstDir, dstLeaf := dircache.SplitPath(remote)
	dstName, err := f.encodeName(dstLeaf)
	if err != nil {
		return nil, err
	}
	// Moving and renaming in the same request matters when both are needed: a
	// two-step move-then-rename can transiently place the file's CURRENT name
	// into a destination folder that already holds an unrelated file with that
	// name, even though the FINAL name is free - the server only allows one
	// active name per folder, so that intermediate state 409s.
	newName := ""
	if dstName != srcObj.file.Name {
		newName = dstName
	}
	err = f.again(func() error {
		dstDirID, err := f.makeDir(ctx, dstDir)
		if err != nil {
			return err
		}
		defer srcObj.wrote()
		defer f.listings.wrote(dstDirID)
		return f.moveFile(ctx, srcObj.file.ID, dstDirID, newName)
	})
	if err != nil {
		return nil, err
	}

	// Return new object. file.Name must reflect the destination leaf, not
	// the source's - a caller that reuses this object as the src of a
	// SECOND Move (e.g. operations.RemoveExisting's restore-on-error path)
	// recomputes srcLeaf from file.Name; a stale name there makes that
	// second move see srcLeaf == dstLeaf and skip the rename entirely,
	// silently leaving the object under the wrong name.
	newFile := srcObj.file
	newFile.Name = dstName
	return &Object{
		fs:     f,
		remote: remote,
		file:   newFile,
	}, nil
}

// DirMove moves src, srcRemote to this remote at dstRemote
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(srcFs, "Can't move directory - not same remote type")
		return fs.ErrorCantDirMove
	}
	return f.again(func() error {
		srcID, _, srcLeaf, dstDirectoryID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, srcFs.root, srcRemote, f.root, dstRemote)
		if err != nil {
			return err
		}
		// The new name goes in the same request, as for files in move
		newName := ""
		if srcLeaf != dstLeaf {
			if newName, err = f.encodeName(dstLeaf); err != nil {
				return err
			}
		}
		defer f.listings.forget()
		err = f.moveFolder(ctx, srcID, dstDirectoryID, newName)
		if hasStatus(err, http.StatusNotFound) {
			srcFs.flushDir("") // again only does that for f
		} else {
			srcFs.flushDir(srcRemote)
		}
		return err
	})
}

// Copy src to this remote using server-side copy operations
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (dst fs.Object, err error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't copy - not same remote type")
		return nil, fs.ErrorCantCopy
	}
	times, err := f.timesOf(ctx, src, fs.MetadataAsOpenOptions(ctx))
	if err != nil {
		return nil, err
	}
	if created, _ := srcObj.hasTimes(ctx, times); !created {
		fs.Debugf(src, "Can't copy - can't set metadata")
		return nil, fs.ErrorCantCopy
	}

	dstDir, dstLeaf := dircache.SplitPath(remote)
	dstName, err := f.encodeName(dstLeaf)
	if err != nil {
		return nil, err
	}
	// The server doesn't replace a file with a copy
	cleanup, err := operations.RemoveExisting(context.WithoutCancel(ctx), f, remote, "server side copy")
	if err != nil {
		return nil, err
	}
	defer cleanup(&err)

	var resp *api.CopyFileResponse
	err = f.again(func() error {
		dstDirID, err := f.makeDir(ctx, dstDir)
		if err != nil {
			return err
		}
		defer f.listings.wrote(dstDirID)
		resp, err = f.copyFile(ctx, srcObj.file.ID, dstDirID, dstName)
		return err
	})
	if hasStatus(err, http.StatusConflict) {
		// The name was free, so this may be the copy, with the answer lost
		file, findErr := f.findFile(ctx, remote)
		if findErr == nil && file.SizeBytes == srcObj.file.SizeBytes && file.ContentHash == srcObj.file.ContentHash && file.UpdatedAt == srcObj.file.UpdatedAt {
			resp, err = &api.CopyFileResponse{FileID: file.ID, Name: file.Name}, nil
		}
	}
	if err != nil {
		return nil, err
	}

	// A server-side copy is byte-identical to the source and the API
	// preserves the source's modification time and content hash onto the
	// copy, so the returned object must report the SOURCE's modtime and hash,
	// not the copy's wall-clock time. Reading "now" here made the object
	// rclone holds in memory disagree with the one read back from the remote
	// (its Fingerprint check compares the two exactly).
	o := &Object{
		fs:     f,
		remote: remote,
		file: api.FileItem{
			ID:          resp.FileID,
			Name:        resp.Name,
			SizeBytes:   srcObj.file.SizeBytes,
			MimeType:    srcObj.file.MimeType,
			Extension:   srcObj.file.Extension,
			Region:      srcObj.file.Region,
			CreatedAt:   srcObj.file.CreatedAt,
			UpdatedAt:   srcObj.file.UpdatedAt,
			ContentHash: srcObj.file.ContentHash,
		},
	}
	if _, modified := o.hasTimes(ctx, times); modified {
		return o, nil
	}
	err = o.SetModTime(ctx, times.modified)
	if err == nil {
		return o, nil
	}
	if removeErr := o.Remove(ctx); removeErr != nil {
		fs.Debugf(o, "Failed to remove copy: %v", removeErr)
	}
	if err == fs.ErrorCantSetModTime {
		fs.Debugf(srcObj, "Can't copy - can't set metadata")
		return nil, fs.ErrorCantCopy
	}
	return nil, err
}

// Purge deletes all the files and the container
func (f *Fs) Purge(ctx context.Context, dir string) error {
	return f.removeDir(ctx, dir, false)
}

// CleanUp empties the trash of the workspace, which has what was deleted with
// other clients
func (f *Fs) CleanUp(ctx context.Context) error {
	// All of it first, as the pages move when files are deleted
	trash, err := f.listFilesAndFolders(ctx, rootID, true)
	if err != nil {
		return err
	}
	var (
		g    errgroup.Group
		errs = errcount.New()
	)
	g.SetLimit(max(fs.GetConfig(ctx).Checkers, 1))
	purge := func(name string, remove func() error) {
		g.Go(func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			err := remove()
			switch {
			case err == nil:
			case hasStatus(err, http.StatusNotFound):
				// gone with the folder it was in
			case ctx.Err() != nil:
				return ctx.Err()
			default:
				fs.Errorf(f, "Failed to delete %q from the trash: %v", name, err)
				errs.Add(err)
			}
			return nil
		})
	}
	for _, folder := range trash.Folders {
		purge(folder.Name, func() error { return f.removeFolder(ctx, folder.ID, false) })
	}
	for _, file := range trash.Files {
		purge(file.Name, func() error { return f.deleteFile(ctx, file.ID) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return errs.Err("couldn't empty the trash")
}

// PublicLink generates a public link to the remote path
func (f *Fs) PublicLink(ctx context.Context, remote string, expire fs.Duration, unlink bool) (string, error) {
	if unlink {
		return "", errors.New("can't remove links, use https://app.dosya.dev to do that")
	}
	o, err := f.NewObject(ctx, remote)
	if err != nil {
		return "", err
	}
	obj := o.(*Object)

	resp, err := f.createShareLink(ctx, obj.file.ID, expire)
	if err != nil {
		return "", err
	}

	return resp.Link.URL, nil
}

// DirCacheFlush resets the directory cache - used in testing as an
// optional interface
func (f *Fs) DirCacheFlush() {
	f.flushDir("")
}

// About gets quota information from the Fs
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	info, err := f.getWorkspaceInfo(ctx)
	if err != nil {
		return nil, err
	}
	usage := &fs.Usage{
		Used:  fs.NewUsageValue(info.Storage.Used),
		Total: fs.NewUsageValue(info.Storage.Total),
		Free:  fs.NewUsageValue(info.Storage.Free),
	}
	return usage, nil
}

// ------------------------------------------------------------
// Object methods
// ------------------------------------------------------------

// String returns a description of the Object
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return o.remote
}

// ModTime returns the modification date of the file
func (o *Object) ModTime(ctx context.Context) time.Time {
	if o.file.UpdatedAt > 0 {
		return time.Unix(int64(o.file.UpdatedAt), 0)
	}
	return time.Unix(int64(o.file.CreatedAt), 0)
}

// Size returns the size of the file
func (o *Object) Size() int64 {
	return o.file.SizeBytes
}

// Fs returns read only access to the Fs that this object is part of
func (o *Object) Fs() fs.Info {
	return o.fs
}

// Hash returns the selected checksum of the file
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	if t != hash.SHA256 {
		return "", hash.ErrUnsupported
	}
	// This is "" for a file uploaded in parts a moment ago, as the server then
	// computes it in the background
	return o.file.ContentHash, nil
}

// Storable says whether this object can be stored
func (o *Object) Storable() bool {
	return true
}

// SetModTime sets the modification time of the file
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	err := o.fs.setModified(ctx, o.file.ID, t)
	if err != nil {
		return err
	}
	o.wrote()
	o.file.UpdatedAt = float64(t.Unix())
	return nil
}

// Metadata returns metadata for an object
//
// It should return nil if there is no Metadata
func (o *Object) Metadata(ctx context.Context) (metadata fs.Metadata, err error) {
	metadata.Set("mtime", o.ModTime(ctx).Format(time.RFC3339Nano))
	if o.file.CreatedAt > 0 {
		// Listings have this if --metadata is set
		metadata.Set("btime", time.Unix(int64(o.file.CreatedAt), 0).Format(time.RFC3339Nano))
	}
	if o.file.MimeType != "" {
		metadata.Set("content-type", o.file.MimeType)
	}
	return metadata, nil
}

// Open opens the file for read
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	size := o.file.SizeBytes
	fs.FixRangeOption(options, size)
	start, end, whole := int64(0), size, true
	var others []fs.OpenOption
	for _, option := range options {
		switch x := option.(type) {
		case *fs.HashesOption:
		case *fs.RangeOption:
			offset, limit := x.Decode(size)
			start, whole = offset, false
			if limit >= 0 {
				end = min(offset+limit, size)
			}
		default:
			others = append(others, option)
		}
	}
	if start >= end {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return o.fs.ahead.newReader(ctx, o, start, end, whole, others)
}

// Update replaces the file content
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	to, err := o.fs.newTarget(ctx, src, o.remote, options)
	if err != nil {
		return err
	}
	defer o.fs.listings.wrote(to.dirID)
	defer o.fs.ahead.changed(o)
	o.fs.ahead.changed(o)

	// Upload as new version of existing file, unless that was gone the last
	// time this was tried
	if fileID := o.file.ID; fileID != "" {
		to.fileID = &fileID
	}
	resp, err := o.fs.uploadFile(ctx, in, src.Size(), src, to)
	if err != nil {
		if hasStatus(err, http.StatusNotFound) {
			o.file.ID = ""
		}
		return o.fs.retryIfGone(err)
	}

	// Update object metadata
	o.file = fileFromUpload(resp, to.times)

	return nil
}

// Remove removes this object
func (o *Object) Remove(ctx context.Context) error {
	defer o.wrote()
	o.fs.ahead.changed(o)
	return o.fs.deleteFile(ctx, o.file.ID)
}

// wrote drops the listings the object is in
func (o *Object) wrote() {
	dir, _ := dircache.SplitPath(o.remote)
	if directoryID, ok := o.fs.dirCache.Get(dir); ok {
		o.fs.listings.wrote(directoryID)
	} else {
		o.fs.listings.forget()
	}
}

// MimeType of an Object if known, "" otherwise
func (o *Object) MimeType(ctx context.Context) string {
	return o.file.MimeType
}

// ID returns the ID of the Object if known, or "" if not
func (o *Object) ID() string {
	return o.file.ID
}

func getRemote(dir, fileName string) string {
	if dir == "" {
		return fileName
	}
	return dir + "/" + fileName
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.PutStreamer     = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.Copier          = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.CleanUpper      = (*Fs)(nil)
	_ fs.PublicLinker    = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.ListRer         = (*Fs)(nil)
	_ fs.OpenChunkWriter = (*Fs)(nil)
	_ dircache.DirCacher = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.MimeTyper       = (*Object)(nil)
	_ fs.Metadataer      = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
