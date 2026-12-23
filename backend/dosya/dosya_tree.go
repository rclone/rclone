package dosya

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/list"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/rest"
)

// Listing.
//
// The server answers the requests for a workspace one after the other, so
// the time a listing takes goes by the number of requests, whatever
// --checkers is. GET /api/sync/tree finds a path and lists what is below it
// in one request. That is used
//
//   - by NewFs, to get the root along with its ID
//   - by ListR, to get everything
//   - by List, to get the rest of a tree that is being walked. rclone lists
//     one folder at a time, so this is when a second folder is listed in the
//     same parent within treeWalkWindow of the first.
//
// A listing that came with the answer to something else is used once, while the
// walk goes on and within treeKeep, and not after this Fs has written to the
// folder.
const (
	treePath         = "/api/sync/tree"
	treeMarkerHeader = "X-Dosya-Tree"  // set on every answer from the route
	treeMaxNames     = 64              // longest path it takes
	treeRootMaxFiles = 1000            // biggest root to get with its ID
	treeConcurrency  = 4               // trees asked for at once by ListR
	treeWalkWindow   = 3 * time.Second // see above
	treeKeep         = 15 * time.Second

	depthNone = "0"   // only what is at the path
	depthOne  = "1"   // and what is in it
	depthAll  = "all" // and everything below that
)

var (
	// errNoTree is returned by getTree for what the tree route can't answer
	errNoTree = errors.New("can't tell from a tree")
	// errMissing is returned by getTree for a path which isn't there
	errMissing = errors.New("path not found")
)

// missingPath is errMissing with what is known of the path
type missingPath struct {
	dirID string   // the last folder on the way that is there
	names []string // the rest of the path
	at    time.Time
}

// Error satisfies the error interface
func (e *missingPath) Error() string {
	return errMissing.Error()
}

// Unwrap returns the error it is
func (e *missingPath) Unwrap() error {
	return errMissing
}

// tree is an answer from the tree route
type tree struct {
	*api.TreeResponse
	subfolders [][]int // the folders in each folder
	firstFile  []int   // the first of the files in each folder
}

// newTree checks that the columns of an answer fit together, so that a
// folder is never listed with less than is in it, and indexes them
func newTree(r *api.TreeResponse) (*tree, error) {
	folders, files := len(r.Folders.ID), len(r.Files.ID)
	if len(r.Folders.Parent) != folders || len(r.Folders.Name) != folders || len(r.Folders.MTime) != folders || len(r.Folders.Closed) != folders ||
		len(r.Files.Name) != files || len(r.Files.Size) != files || len(r.Files.MTime) != files || len(r.Files.Mime) != files || len(r.Files.Hash) != files ||
		(len(r.Files.Created) != files && len(r.Files.Created) != 0) {
		return nil, errors.New("bad tree from server: columns differ in length")
	}
	for _, mime := range r.Files.Mime {
		if mime >= len(r.Mimes) {
			return nil, errors.New("bad tree from server: missing MIME type")
		}
	}
	t := &tree{TreeResponse: r}
	if t.isFile() {
		if files != 1 {
			return nil, fmt.Errorf("bad tree from server: %d files for one", files)
		}
		return t, nil
	}
	if folders == 0 || len(r.Files.N) > folders {
		return nil, errors.New("bad tree from server: missing folders")
	}
	t.subfolders = make([][]int, folders)
	for i, parent := range r.Folders.Parent {
		if i == 0 {
			continue
		}
		if parent < 0 || parent >= i {
			return nil, errors.New("bad tree from server: folder before its parent")
		}
		t.subfolders[parent] = append(t.subfolders[parent], i)
	}
	next := 0
	for _, n := range r.Files.N {
		if n < 0 {
			return nil, errors.New("bad tree from server: negative count")
		}
		t.firstFile = append(t.firstFile, next)
		next += n
	}
	if next != files {
		return nil, fmt.Errorf("bad tree from server: expected %d files, but got %d", next, files)
	}
	return t, nil
}

// isFile returns whether the tree is of a path to a file
func (t *tree) isFile() bool {
	return t.Kind == "file"
}

// file returns file i
func (t *tree) file(i int) api.FileItem {
	file := api.FileItem{
		ID:          t.Files.ID[i],
		Name:        t.Files.Name[i],
		SizeBytes:   t.Files.Size[i],
		UpdatedAt:   float64(t.Files.MTime[i]),
		ContentHash: t.Files.Hash[i],
	}
	if mime := t.Files.Mime[i]; mime >= 0 {
		file.MimeType = t.Mimes[mime]
	}
	if len(t.Files.Created) > 0 {
		file.CreatedAt = float64(t.Files.Created[i])
	}
	return file
}

// listing returns what is in folder i, or false if that wasn't listed
func (t *tree) listing(i int) (*api.ListResponse, bool) {
	if i >= len(t.Files.N) || t.Folders.Closed[i] != 0 {
		return nil, false
	}
	listing := &api.ListResponse{
		Folders: make([]api.FolderItem, 0, len(t.subfolders[i])),
		Files:   make([]api.FileItem, 0, t.Files.N[i]),
	}
	for _, j := range t.subfolders[i] {
		listing.Folders = append(listing.Folders, api.FolderItem{
			ID:        t.Folders.ID[j],
			Name:      t.Folders.Name[j],
			CreatedAt: float64(t.Folders.MTime[j]),
		})
	}
	for j := t.firstFile[i]; j < t.firstFile[i]+t.Files.N[i]; j++ {
		listing.Files = append(listing.Files, t.file(j))
	}
	return listing, true
}

// askTree asks for what is at path, the names on it as the server has them,
// below the folder dirID and, to depth, below that. maxFiles is the most files
// to list, 0 for the most the server will.
//
// It returns errNoTree if the server doesn't have the route.
func (f *Fs) askTree(ctx context.Context, dirID string, path []string, depth string, maxFiles int) (*api.TreeResponse, error) {
	if f.listings.noTree.Load() || len(path) > treeMaxNames {
		return nil, errNoTree
	}
	opts := rest.Opts{
		Method: "GET",
		Path:   treePath,
		Parameters: map[string][]string{
			"workspace_id": {f.opt.WorkspaceID},
			"depth":        {depth},
			"p":            path,
		},
	}
	if dirID != rootID {
		opts.Parameters["folder_id"] = []string{dirID}
	}
	if maxFiles > 0 {
		opts.Parameters["max_files"] = []string{strconv.Itoa(maxFiles)}
	}
	if fs.GetConfig(ctx).Metadata {
		opts.Parameters["created"] = []string{"1"}
	}

	var result api.TreeResponse
	noRoute := false
	err := f.pacer.Call(func() (bool, error) {
		result = api.TreeResponse{}
		resp, err := f.rest.CallJSON(ctx, &opts, nil, &result)
		if resp != nil && resp.Header.Get(treeMarkerHeader) != "" {
			f.listings.hasTree.Store(true)
		} else {
			// Without the route a key that is limited to a workspace or a
			// folder is refused instead. If it isn't allowed to list at all
			// then so is what is tried next.
			noRoute = hasStatus(err, http.StatusNotFound, http.StatusForbidden)
		}
		return shouldRetry(ctx, resp, err)
	})
	if noRoute {
		if !f.listings.hasTree.Load() {
			fs.Debugf(f, "Server can't list a tree, listing folder by folder from now on")
			f.listings.noTree.Store(true)
		}
		return nil, errNoTree
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't list files: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("API error: %s", result.Error)
	}
	return &result, nil
}

// getTree does askTree for the path of names.
//
// It returns errMissing, as a *missingPath, if there is nothing at the path and
// errNoTree if that has to be found out by listing the folders on the way. The
// IDs of those it did find are noted for FindLeaf.
func (f *Fs) getTree(ctx context.Context, dirID string, names []string, depth string, maxFiles int) (*tree, error) {
	path := make([]string, len(names))
	for i, name := range names {
		path[i] = f.opt.Enc.FromStandardName(name)
	}
	result, err := f.askTree(ctx, dirID, path, depth, maxFiles)
	var apiErr *api.Error
	if errors.As(err, &apiErr) && apiErr.ErrorCode == "path_not_found" {
		dirID, names = f.listings.noteFolders(dirID, names, apiErr.Chain)
		if len(names) > 0 {
			if !f.exactName(names[0]) {
				return nil, errNoTree
			}
			f.listings.noteFolder(dirID, names[0], "")
		}
		return nil, &missingPath{dirID: dirID, names: names, at: time.Now()}
	}
	if err != nil {
		return nil, err
	}
	t, err := newTree(result)
	if err != nil {
		return nil, err
	}
	f.listings.noteFolders(dirID, names, t.Chain)
	if len(names) == 0 && !t.isFile() {
		// The root of the workspace has no ID
		t.Folders.ID[0] = dirID
	}
	return t, nil
}

// exactName returns whether leaf can only be stored as leaf.
//
// The encoding replaces some characters. A name with one of those is stored
// with the replacement if rclone made it and may be with the character itself
// if not, so not finding one of them doesn't mean that there isn't the other.
func (f *Fs) exactName(leaf string) bool {
	return f.opt.Enc.FromStandardName(leaf) == leaf && encoder.Standard.Decode(leaf) == leaf && trimName(leaf) == leaf
}

// listings is what came with the answer to one question and may be the
// answer to the next
type listings struct {
	// What NewFs found missing of the root
	missing atomic.Pointer[missingPath]

	keep    time.Duration            // how long to hold on to any of this
	noTree  atomic.Bool              // the server doesn't have the tree route
	hasTree atomic.Bool              // the server has the tree route
	flushed atomic.Int64             // how often forget was called, written with mu held
	mu      sync.Mutex               // protects the below
	held    map[string]heldListing   // by folder ID
	folders map[folderKey]heldFolder // for FindLeaf
	files   map[string]heldFile      // for NewObject, by remote
	calls   map[*treeCall]struct{}   // trees on their way
	walks   map[string]walked        // by ID of the parent of the folders being listed
	noWalk  bool                     // asking for a tree has failed
	expiry  *time.Timer              // set while listings are held
}

// heldListing is the listing of one folder in a tree
type heldListing struct {
	tree   *tree
	folder int
	at     time.Time
	used   *time.Time // when any of the tree was used last
}

// folderKey is a folder the way FindLeaf is asked for it
type folderKey struct{ parentID, leaf string }

// heldFolder is the ID of a folder or "" for one that isn't there
type heldFolder struct {
	id string
	at time.Time
}

// heldFile is a file and the ID of the folder it is in
type heldFile struct {
	dirID string
	file  api.FileItem
	at    time.Time
}

// treeCall is a tree on its way
type treeCall struct {
	dirID    string          // folder it is all of, if it is
	done     chan struct{}   // closed when it is here
	complete bool            // set by then
	written  map[string]bool // folders written to since it was asked for
	stale    bool            // set if any of them may have been
}

// walked is the listing of the folders in one parent, one by one
type walked struct {
	last   string // ID of the last one
	at     time.Time
	got    time.Time // when all of the parent was asked for
	tooBig bool      // the parent is too big for one answer
}

func newListings() *listings {
	return &listings{
		keep:    treeKeep,
		held:    map[string]heldListing{},
		folders: map[folderKey]heldFolder{},
		files:   map[string]heldFile{},
		calls:   map[*treeCall]struct{}{},
		walks:   map[string]walked{},
	}
}

// noteFolder notes the ID of a folder, "" if it isn't there
func (l *listings) noteFolder(parentID, leaf, id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.folders) >= 1000 {
		clear(l.folders) // nobody has asked for them
	}
	l.folders[folderKey{parentID, leaf}] = heldFolder{id: id, at: time.Now()}
}

// noteFolders notes the folders found on the path of names below dirID and
// returns the last of them and the names after that
func (l *listings) noteFolders(dirID string, names []string, chain [][2]string) (string, []string) {
	for len(names) > 0 && len(chain) > 0 {
		l.noteFolder(dirID, names[0], chain[0][0])
		dirID = chain[0][0]
		names, chain = names[1:], chain[1:]
	}
	return dirID, names
}

// takeFolder returns the ID of a folder, "" if it isn't there, if noted
func (l *listings) takeFolder(parentID, leaf string) (id string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := folderKey{parentID, leaf}
	h, ok := l.folders[key]
	delete(l.folders, key)
	return h.id, ok && time.Since(h.at) <= l.keep
}

// forgetMissing drops the notes of folders that aren't there
func (l *listings) forgetMissing() {
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.folders, func(_ folderKey, h heldFolder) bool { return h.id == "" })
}

// noteFile notes the file at remote, which is in the folder dirID
func (l *listings) noteFile(dirID, remote string, file api.FileItem) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.files) >= 1000 {
		clear(l.files) // nobody has asked for them
	}
	l.files[remote] = heldFile{dirID: dirID, file: file, at: time.Now()}
}

// takeFile returns the file at remote if noted
func (l *listings) takeFile(remote string) (file api.FileItem, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.files[remote]
	delete(l.files, remote)
	return h.file, ok && time.Since(h.at) <= l.keep
}

// take returns the listing of a folder if it is held
func (l *listings) take(dirID string) (*api.ListResponse, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.held[dirID]
	delete(l.held, dirID)
	// That is recent enough for a walk, but not once that has ended
	if !ok || time.Since(h.at) > l.keep || time.Since(*h.used) > treeWalkWindow {
		return nil, false
	}
	*h.used = time.Now()
	return h.tree.listing(h.folder)
}

// expire drops the listings held for too long
func (l *listings) expire() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expiry = nil
	for dirID, h := range l.held {
		if time.Since(h.at) >= l.keep {
			delete(l.held, dirID)
		}
	}
	l.setExpiry()
}

// setExpiry has expire run if anything is held. Call with mu held.
func (l *listings) setExpiry() {
	if l.expiry == nil && len(l.held) > 0 {
		l.expiry = time.AfterFunc(l.keep, l.expire)
	}
}

// wrote drops the listing of a folder which has been written to
func (l *listings) wrote(dirID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, dirID)
	for remote, h := range l.files {
		if h.dirID == dirID {
			delete(l.files, remote)
		}
	}
	for call := range l.calls {
		call.written[dirID] = true
	}
}

// forget drops everything
func (l *listings) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.held)
	clear(l.folders)
	clear(l.files)
	l.flushed.Add(1)
	for call := range l.calls {
		call.stale = true
	}
}

// begin notes that a tree is on its way. Call with mu held.
func (l *listings) begin(dirID string) *treeCall {
	call := &treeCall{dirID: dirID, done: make(chan struct{}), written: map[string]bool{}}
	l.calls[call] = struct{}{}
	return call
}

// end holds the listings of a tree, if there is one, starting with that of
// folder first
func (l *listings) end(call *treeCall, t *tree, first int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer close(call.done)
	delete(l.calls, call)
	if t == nil || t.isFile() {
		return
	}
	call.complete = t.Complete
	if call.stale {
		return
	}
	now := time.Now()
	used := now
	for i := first; i < len(t.Files.N); i++ {
		if dirID := t.Folders.ID[i]; !call.written[dirID] {
			l.held[dirID] = heldListing{tree: t, folder: i, at: now, used: &used}
		}
	}
	l.setExpiry()
}

// holdTree does getTree and holds the listings in it
func (f *Fs) holdTree(ctx context.Context, dirID string, names []string, depth string, maxFiles int) (*tree, error) {
	f.listings.mu.Lock()
	call := f.listings.begin("")
	f.listings.mu.Unlock()
	t, err := f.getTree(ctx, dirID, names, depth, maxFiles)
	f.listings.end(call, t, 0)
	return t, err
}

// nearest finds the root and returns the last folder on the way to dir that is
// in the directory cache and the names after that
func (f *Fs) nearest(ctx context.Context, dir string, create bool) (dirID string, names []string, err error) {
	f.rootMu.RLock()
	defer f.rootMu.RUnlock()
	if err = f.dirCache.FindRoot(ctx, create); err != nil {
		return "", nil, err
	}
	for {
		dirID, ok := f.dirCache.Get(dir)
		if ok || dir == "" {
			slices.Reverse(names)
			return dirID, names, nil
		}
		var leaf string
		dir, leaf = dircache.SplitPath(dir)
		names = append(names, leaf)
	}
}

// findFile finds the file at remote
func (f *Fs) findFile(ctx context.Context, remote string) (file api.FileItem, err error) {
	if file, ok := f.listings.takeFile(remote); ok {
		return file, nil
	}
	dir, leaf := dircache.SplitPath(remote)
	if leaf == "" {
		return file, fs.ErrorObjectNotFound
	}
	dirID, names, err := f.nearest(ctx, dir, false)
	if err == fs.ErrorDirNotFound {
		return file, fs.ErrorObjectNotFound
	} else if err != nil {
		return file, err
	}
	var listing *api.ListResponse
	if len(names) == 0 {
		listing, _ = f.listings.take(dirID)
	}
	if listing == nil {
		t, treeErr := f.getTree(ctx, dirID, append(names, leaf), depthNone, 0)
		if treeErr != nil && !errors.Is(treeErr, errMissing) && !errors.Is(treeErr, errNoTree) {
			return file, treeErr
		}
		// This gets the folders that found into the directory cache
		dirID, err = f.dirCache.FindDir(ctx, dir, false)
		if err == fs.ErrorDirNotFound || errors.Is(treeErr, errMissing) {
			return file, fs.ErrorObjectNotFound
		} else if err != nil {
			return file, err
		}
		if t != nil && t.isFile() {
			return t.file(0), nil
		}
		listing, err = f.listFolder(ctx, dirID)
		if err != nil {
			return file, err
		}
	}
	for _, file := range listing.Files {
		if f.opt.Enc.ToStandardName(file.Name) == leaf {
			return file, nil
		}
	}
	return file, fs.ErrorObjectNotFound
}

// otherSpelling returns the ID of the file to upload to if it got its name from
// something that doesn't replace any characters, and nil if there is none. The
// server doesn't know that this is the name rclone would give it, so it would
// make another file instead of a new version of this one.
func (f *Fs) otherSpelling(ctx context.Context, to target) (fileID *string, err error) {
	leaf := path.Base(to.remote)
	if f.opt.Enc.FromStandardName(leaf) == leaf || f.opt.Enc.ToStandardName(leaf) != leaf {
		return nil, nil
	}
	found, err := f.askTree(ctx, to.dirID, []string{leaf}, depthNone, 0)
	var apiErr *api.Error
	if errors.Is(err, errNoTree) || (errors.As(err, &apiErr) && apiErr.ErrorCode == "path_not_found") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if found.Kind != "file" || len(found.Files.ID) != 1 {
		return nil, nil
	}
	return &found.Files.ID[0], nil
}

// findListing finds the folder dir and lists it
func (f *Fs) findListing(ctx context.Context, dir string) (listing *api.ListResponse, err error) {
	dirID, names, err := f.nearest(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		_, err = f.holdTree(ctx, dirID, names, depthOne, 0)
		if err != nil && !errors.Is(err, errMissing) && !errors.Is(err, errNoTree) {
			return nil, err
		}
	}
	dirID, err = f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	if listing, ok := f.listings.take(dirID); ok {
		return listing, nil
	}
	// The first tree can turn out too big, and then it is one of dir alone
	for range 2 {
		call := f.walking(ctx, dir, dirID)
		if call == nil {
			break
		}
		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if listing, ok := f.listings.take(dirID); ok {
			return listing, nil
		}
		if call.complete {
			break
		}
	}
	return f.listFolder(ctx, dirID)
}

// listFolder lists one folder
func (f *Fs) listFolder(ctx context.Context, dirID string) (*api.ListResponse, error) {
	t, err := f.getTree(ctx, dirID, nil, depthOne, 0)
	if err != nil && !errors.Is(err, errNoTree) {
		return nil, err
	}
	if t != nil {
		if listing, ok := t.listing(0); ok {
			return listing, nil
		}
	}
	return f.listFilesAndFolders(ctx, dirID, false)
}

// walking returns the tree that should have the listing of the folder dir in
// it, or nil if it doesn't look like dir is being listed as part of a tree.
// It asks for the tree if it isn't on its way already.
func (f *Fs) walking(ctx context.Context, dir, dirID string) *treeCall {
	l := f.listings
	l.mu.Lock()
	defer l.mu.Unlock()
	if dir == "" || l.noWalk || l.noTree.Load() || fs.GetConfig(ctx).MaxDepth > 0 {
		return nil
	}
	parent, _ := dircache.SplitPath(dir)
	parentID, ok := f.dirCache.Get(parent)
	if !ok {
		return nil
	}
	for at := parent; ; at, _ = dircache.SplitPath(at) {
		id, _ := f.dirCache.Get(at)
		for call := range l.calls {
			if call.dirID != "" && call.dirID == id {
				return call
			}
		}
		if at == "" {
			break
		}
	}

	now := time.Now()
	if len(l.walks) >= 1000 {
		for id, w := range l.walks {
			if now.Sub(w.at) > treeWalkWindow && now.Sub(w.got) > treeKeep {
				delete(l.walks, id)
			}
		}
	}
	w := l.walks[parentID]
	if now.Sub(w.at) > treeWalkWindow {
		w = walked{got: w.got}
	}
	isWalk := w.last != dirID && (w.last != "" || w.tooBig)
	w.last, w.at = dirID, now
	l.walks[parentID] = w
	if !isWalk {
		return nil
	}

	treeID, first := parentID, 1 // the parent has been listed already
	if w.tooBig {
		treeID, first = dirID, 0
	}
	// What lists the same folders again, or makes or removes some in between,
	// doesn't need all of it every time
	w = l.walks[treeID]
	if now.Sub(w.got) <= treeKeep {
		return nil
	}
	w.got = now
	l.walks[treeID] = w
	call := l.begin(treeID)
	go func() {
		// Others may be waiting for this, so don't stop it with ctx
		t, err := f.getTree(context.WithoutCancel(ctx), treeID, nil, depthAll, 0)
		l.mu.Lock()
		if t != nil && !t.Complete {
			l.walks[treeID] = walked{tooBig: true, at: time.Now(), got: now}
		}
		if err != nil && !errors.Is(err, errNoTree) && !hasStatus(err, http.StatusForbidden, http.StatusNotFound) {
			fs.Debugf(f, "Listing folder by folder from now on: %v", err)
			l.noWalk = true
		}
		l.mu.Unlock()
		l.end(call, t, first)
	}()
	return call
}

// putDir puts the ID of a folder that was listed in the directory cache, unless
// anything has been flushed since, as the ID may be from before that
func (f *Fs) putDir(dir, dirID string, since int64) {
	f.listings.mu.Lock()
	defer f.listings.mu.Unlock()
	if f.listings.flushed.Load() == since {
		f.dirCache.Put(dir, dirID)
	}
}

// branch is a folder for ListR to list and then what is in it
type branch struct {
	dir, dirID string
	locked     bool

	entries fs.DirEntries
	more    []branch // folders that weren't listed with this one
	err     error
}

// list lists the folder and as much below it as comes with it
func (b branch) list(ctx context.Context, f *Fs) branch {
	var t *tree
	since := f.listings.flushed.Load()
	if !b.locked {
		t, b.err = f.getTree(ctx, b.dirID, nil, depthAll, 0)
		if b.err != nil && !errors.Is(b.err, errNoTree) {
			return b
		}
	}
	if t == nil || len(t.Files.N) == 0 {
		var listing *api.ListResponse
		listing, b.err = f.listFilesAndFolders(ctx, b.dirID, false)
		if b.err != nil {
			return b
		}
		b.entries = f.entries(ctx, b.dir, listing, since)
		for _, folder := range listing.Folders {
			b.more = append(b.more, branch{dir: getRemote(b.dir, f.opt.Enc.ToStandardName(folder.Name)), dirID: folder.ID})
		}
		return b
	}
	b.err = nil
	dirs := make([]string, len(t.Folders.ID))
	dirs[0] = b.dir
	for i, dirID := range t.Folders.ID {
		if i > 0 {
			dirs[i] = getRemote(dirs[t.Folders.Parent[i]], f.opt.Enc.ToStandardName(t.Folders.Name[i]))
		}
		if listing, ok := t.listing(i); ok {
			b.entries = append(b.entries, f.entries(ctx, dirs[i], listing, since)...)
		} else {
			b.more = append(b.more, branch{dir: dirs[i], dirID: dirID, locked: t.Folders.Closed[i] != 0})
		}
	}
	return b
}

// ListR lists the objects and directories of the Fs starting
// from dir recursively into out.
//
// dir should be "" to start from the root, and should not
// have trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
//
// It should call callback for each tranche of entries read.
// These need not be returned in any particular order.  If
// callback returns an error then the listing will stop
// immediately.
//
// Don't implement this unless you have a more efficient way
// of listing recursively that doing a directory traversal.
func (f *Fs) ListR(ctx context.Context, dir string, callback fs.ListRCallback) (err error) {
	return f.again(func() error { return f.listR(ctx, dir, callback) })
}

// listR does ListR with what is in the directory cache
func (f *Fs) listR(ctx context.Context, dir string, callback fs.ListRCallback) (err error) {
	directoryID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	helper := list.NewHelper(callback)
	checkers := max(fs.GetConfig(ctx).Checkers, 1)
	listed := make(chan branch, max(checkers, treeConcurrency))
	todo, running := []branch{{dir: dir, dirID: directoryID}}, 0
	// Listing a locked folder is an error, so do that after the others
	var locked []branch
	for len(todo) > 0 || running > 0 || len(locked) > 0 {
		if len(todo) == 0 && running == 0 {
			if err = helper.Flush(); err != nil {
				return err
			}
			todo, locked = locked[:1:1], locked[1:]
		}
		concurrency := treeConcurrency
		if f.listings.noTree.Load() {
			concurrency = checkers
		}
		if len(todo) > 0 && running < concurrency {
			b := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			running++
			go func() { listed <- b.list(ctx, f) }()
			continue
		}
		b := <-listed
		running--
		if b.err != nil {
			if b.dir != dir && hasStatus(b.err, http.StatusNotFound) {
				// Not for again, as some of it has been listed
				return fmt.Errorf("directory %q was removed while it was being listed: %v", b.dir, b.err)
			}
			return b.err
		}
		for _, entry := range b.entries {
			if err = helper.Add(entry); err != nil {
				return err
			}
		}
		// The next one is the last, and they are to be listed in order
		for _, more := range slices.Backward(b.more) {
			if more.locked {
				locked = append(locked, more)
			} else {
				todo = append(todo, more)
			}
		}
	}
	return helper.Flush()
}
