package dosya

import (
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/require"
)

// fakeServer is a workspace held in memory, with as much of the API as the
// backend uses. It notes the requests, as they are what takes the time.
type fakeServer struct {
	t       testing.TB
	url     string
	mu      sync.Mutex
	lastID  int
	folders map[string]*fakeFolder // by ID, which is "" for the root
	files   map[string]*fakeFile   // by ID
	uploads map[string]*fakeUpload // by ID of the session
	asked   []string               // the route of each request
	hooks   map[string]fakeHook    // by route

	noTree   bool              // the server is from before GET /api/sync/tree
	maxFiles int               // most files in an answer to that
	parallel bool              // parts can be sent before the first one is there
	trash    map[string]string // names by ID
	charged  map[string]int    // number of links to a file that were asked for, by ID
	blobs    map[string]string // contents of the versions there are links to
}

type fakeFolder struct {
	api.FolderItem
	parent string
	locked bool
}

type fakeFile struct {
	api.FileItem
	parent, content string
}

type fakeUpload struct {
	api.UploadInitRequest
	total int            // number of parts, 0 if it isn't known
	parts map[int]string // by number
}

const fakePartSize = 5

const (
	linkRoute  = "GET /api/files/{id}/download"
	linksRoute = "POST /api/files/download-urls"
	blobRoute  = "GET /blob/{id}/{version}" // of the storage
)

// fakeHook gets a request instead of serve, which answers it
type fakeHook func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc)

func newFakeServer(t testing.TB) *fakeServer {
	s := &fakeServer{
		t:        t,
		folders:  map[string]*fakeFolder{"": {parent: "none"}},
		files:    map[string]*fakeFile{},
		uploads:  map[string]*fakeUpload{},
		hooks:    map[string]fakeHook{},
		maxFiles: 20000,
		trash:    map[string]string{},
		charged:  map[string]int{},
		blobs:    map[string]string{},
	}
	mux := http.NewServeMux()
	for route, answer := range map[string]func(r *http.Request) (status int, out any){
		"GET /api/files":                   s.list,
		"GET /api/sync/tree":               s.tree,
		"POST /api/folders":                s.createFolder,
		"DELETE /api/folders/{id}":         s.deleteFolder,
		"PUT /api/folders/{id}/move":       s.moveFolder,
		"DELETE /api/files/{id}":           s.deleteFile,
		"PUT /api/files/{id}/move":         s.moveFile,
		"POST /api/files/{id}/copy":        s.copyFile,
		"POST /api/upload/init":            s.initUpload,
		"PUT /api/upload/file":             s.uploadFile,
		"PUT /api/upload/{id}/part/{part}": s.uploadPart,
		"POST /api/upload/{id}/complete":   s.completeUpload,
		"DELETE /api/upload/{id}":          s.abortUpload,
		"PUT /api/files/{id}/modified":     s.setModified,
	} {
		s.handle(mux, route, func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			status, out := answer(r)
			if !s.noTree {
				w.Header().Set(treeMarkerHeader, "1")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(out)
		})
	}
	s.handle(mux, linkRoute, s.download)
	s.handle(mux, linksRoute, s.downloadURLs)
	s.handle(mux, blobRoute, s.blob)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *fakeServer) handle(mux *http.ServeMux, route string, serve http.HandlerFunc) {
	mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.asked = append(s.asked, route)
		hook := s.hooks[route]
		s.mu.Unlock()
		if hook == nil {
			serve(w, r)
		} else {
			hook(w, r, serve)
		}
	})
}

// hook has fn get the requests to route from now on
func (s *fakeServer) hook(route string, fn fakeHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks[route] = fn
}

// hookOnce has fn get the next request to route
func (s *fakeServer) hookOnce(route string, fn fakeHook) {
	var once sync.Once
	s.hook(route, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		first := false
		once.Do(func() { first = true })
		if first {
			fn(w, r, serve)
		} else {
			serve(w, r)
		}
	})
}

// newFs makes the backend for root
func (s *fakeServer) newFs(root string) (*Fs, error) {
	fsInfo := fs.MustFind("dosya")
	config := fs.ConfigMap(fsInfo.Prefix, fsInfo.Options, "", configmap.Simple{"api_url": s.url, "workspace_id": "ws_test"})
	f, err := NewFs(context.Background(), "fake", root, config)
	if f == nil {
		return nil, err
	}
	return f.(*Fs), err
}

// mustFs makes the backend for root and forgets what that asked for
func (s *fakeServer) mustFs(root string) *Fs {
	f, err := s.newFs(root)
	require.NoError(s.t, err)
	s.requests()
	return f
}

// requests returns the routes asked for since the last call
func (s *fakeServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := s.asked
	s.asked = nil
	return asked
}

// mkdir makes the folders of a path and returns the last one
func (s *fakeServer) mkdir(dir string) *fakeFolder {
	s.mu.Lock()
	defer s.mu.Unlock()
	folder, _ := s.makePath("", dir)
	return folder
}

// write makes a file, or a new version of it, and the folders it is in
func (s *fakeServer) write(remote, content string) *fakeFile {
	parent := ""
	if dir := path.Dir(remote); dir != "." {
		parent = s.mkdir(dir).ID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store(parent, path.Base(remote), content, 1600000000)
}

// remove removes a folder and what is in it, as another client would
func (s *fakeServer) remove(dir string) {
	id := s.mkdir(dir).ID
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeFolder(id)
}

// contents returns what is in the files by path
func (s *fakeServer) contents() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	contents := map[string]string{}
	for _, file := range s.files {
		contents[s.path(file.parent)+file.Name] = file.content
	}
	return contents
}

// entries describes what is below root as describe does
func (s *fakeServer) entries(root string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for id := range s.folders {
		if dir, ok := strings.CutPrefix(s.path(id), root+"/"); ok && dir != "" {
			out = append(out, fmt.Sprintln(dir, id))
		}
	}
	for id, file := range s.files {
		if remote, ok := strings.CutPrefix(s.path(file.parent)+file.Name, root+"/"); ok {
			out = append(out, fmt.Sprintln(remote, id, file.SizeBytes, int64(file.UpdatedAt), file.ContentHash, file.MimeType))
		}
	}
	sort.Strings(out)
	return out
}

// The functions below are called with the lock held

func (s *fakeServer) newID(prefix string) string {
	s.lastID++
	return fmt.Sprintf("%s_%d", prefix, s.lastID)
}

// path returns the path of a folder with a slash at the end
func (s *fakeServer) path(id string) string {
	if id == "" {
		return ""
	}
	return s.path(s.folders[id].parent) + s.folders[id].Name + "/"
}

// inside returns what is in a folder by name
func (s *fakeServer) inside(parent string) (folders []*fakeFolder, files []*fakeFile) {
	for _, folder := range s.folders {
		if folder.parent == parent {
			folders = append(folders, folder)
		}
	}
	for _, file := range s.files {
		if file.parent == parent {
			files = append(files, file)
		}
	}
	slices.SortFunc(folders, func(a, b *fakeFolder) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(files, func(a, b *fakeFile) int { return cmp.Compare(a.Name, b.Name) })
	return folders, files
}

// named returns the folder and the file called name in a folder, nil if there
// is none
func (s *fakeServer) named(parent, name string) (folder *fakeFolder, file *fakeFile) {
	for _, folder = range s.folders {
		if folder.parent == parent && folder.Name == name {
			break
		}
		folder = nil
	}
	for _, file = range s.files {
		if file.parent == parent && file.Name == name {
			break
		}
		file = nil
	}
	return folder, file
}

// makePath finds or makes the folders of a path and returns the last one and
// those that it made
func (s *fakeServer) makePath(parent, dir string) (folder *fakeFolder, made []api.FolderItem) {
	for name := range strings.SplitSeq(dir, "/") {
		folder, _ = s.named(parent, name)
		if folder == nil {
			folder = &fakeFolder{parent: parent}
			folder.ID, folder.Name, folder.CreatedAt = s.newID("fld"), name, 1500000000
			folder.ParentID = &folder.parent
			s.folders[folder.ID] = folder
			made = append(made, folder.FolderItem)
		}
		parent = folder.ID
	}
	return folder, made
}

func (s *fakeServer) store(parent, name, content string, modTime int64) *fakeFile {
	_, file := s.named(parent, name)
	if file == nil {
		file = &fakeFile{parent: parent}
		file.ID, file.Name, file.CreatedAt = s.newID("fil"), name, 1500000000
		file.MimeType = fs.MimeTypeFromName(name)
		s.files[file.ID] = file
	}
	sum := sha256.Sum256([]byte(content))
	file.content, file.SizeBytes, file.UpdatedAt, file.ContentHash = content, int64(len(content)), float64(modTime), hex.EncodeToString(sum[:])
	return file
}

func (s *fakeServer) removeFolder(id string) {
	folders, files := s.inside(id)
	for _, folder := range folders {
		s.removeFolder(folder.ID)
	}
	for _, file := range files {
		delete(s.files, file.ID)
	}
	delete(s.folders, id)
}

// decode returns what was sent with a request
func decode[T any](r *http.Request) (in T) {
	_ = json.NewDecoder(r.Body).Decode(&in)
	return in
}

// idOf returns the ID in a request, where the root is null
func idOf(id *string) string {
	if id == nil {
		return ""
	}
	return *id
}

func refuse(status int, message string) (int, any) {
	return status, &api.Error{Message: message}
}

func (s *fakeServer) list(r *http.Request) (int, any) {
	q := r.URL.Query()
	if q.Get("deleted") == "1" {
		return s.listTrash(q)
	}
	folder := s.folders[q.Get("folder_id")]
	if folder == nil {
		return refuse(http.StatusNotFound, "Folder not found")
	} else if folder.locked {
		return refuse(http.StatusForbidden, "folder_locked")
	}
	var out api.ListResponse
	out.OK = true
	folders, files := s.inside(folder.ID)
	for _, folder := range folders {
		out.Folders = append(out.Folders, folder.FolderItem)
	}
	perPage, _ := strconv.Atoi(q.Get("per_page"))
	for _, file := range files {
		if file.Name <= q.Get("cursor") {
			continue
		}
		if len(out.Files) == perPage {
			out.Pagination.NextCursor = out.Files[perPage-1].Name
			break
		}
		out.Files = append(out.Files, file.FileItem)
	}
	return http.StatusOK, out
}

// listTrash lists the trash, the pages of which only have numbers
func (s *fakeServer) listTrash(q url.Values) (int, any) {
	page, _ := strconv.Atoi(q.Get("page"))
	perPage, _ := strconv.Atoi(q.Get("per_page"))
	var out api.ListResponse
	out.OK = true
	for _, id := range slices.Sorted(maps.Keys(s.trash)) {
		if strings.HasPrefix(id, "fld") {
			out.Folders = append(out.Folders, api.FolderItem{ID: id, Name: s.trash[id]})
		} else {
			out.Files = append(out.Files, api.FileItem{ID: id, Name: s.trash[id]})
		}
	}
	out.Pagination.TotalPages = (len(out.Files) + perPage - 1) / perPage
	out.Files = out.Files[min((page-1)*perPage, len(out.Files)):min(page*perPage, len(out.Files))]
	return http.StatusOK, out
}

// purge deletes what is in the trash
func (s *fakeServer) purge(id string) (int, any) {
	delete(s.trash, id)
	return http.StatusOK, api.DeleteFolderResponse{Response: api.Response{OK: true}, Permanent: true, Complete: true}
}

func (s *fakeServer) tree(r *http.Request) (int, any) {
	q := r.URL.Query()
	folder := s.folders[q.Get("folder_id")]
	if s.noTree || folder == nil {
		return refuse(http.StatusNotFound, "Not found")
	}
	chain := [][2]string{}
	for i, name := range q["p"] {
		next, file := s.named(folder.ID, name)
		if next == nil && file != nil && i == len(q["p"])-1 {
			out := &api.TreeResponse{Response: api.Response{OK: true}, Kind: "file", Complete: true, Chain: chain}
			addFile(out, file)
			return http.StatusOK, out
		} else if next == nil {
			return http.StatusNotFound, &api.Error{Message: "Not found", ErrorCode: "path_not_found", Chain: chain}
		}
		chain = append(chain, [2]string{next.ID, next.Name})
		folder = next
	}
	if folder.locked && q.Get("depth") != depthNone {
		return refuse(http.StatusForbidden, "folder_locked")
	}
	limit := s.maxFiles
	if n, _ := strconv.Atoi(q.Get("max_files")); n > 0 {
		limit = min(limit, n)
	}
	out := s.treeOf(folder, q.Get("depth"), limit)
	out.Chain = chain
	if q.Get("created") == "" {
		out.Files.Created = nil
	}
	return http.StatusOK, out
}

// treeOf returns a folder with what is below it to depth, or less if that is
// more than limit files
func (s *fakeServer) treeOf(folder *fakeFolder, depth string, limit int) *api.TreeResponse {
	out := &api.TreeResponse{Response: api.Response{OK: true}, Kind: "folder", Complete: true}
	add := func(folder *fakeFolder, parent int) {
		closed := 0
		if folder.locked {
			closed = 1
		}
		out.Folders.ID = append(out.Folders.ID, folder.ID)
		out.Folders.Parent = append(out.Folders.Parent, parent)
		out.Folders.Name = append(out.Folders.Name, folder.Name)
		out.Folders.MTime = append(out.Folders.MTime, int64(folder.CreatedAt))
		out.Folders.Closed = append(out.Folders.Closed, closed)
	}
	add(folder, -1)
	for i := 0; i < len(out.Folders.ID) && (depth == depthAll || (depth == depthOne && i == 0)); i++ {
		var folders []*fakeFolder
		var files []*fakeFile
		if out.Folders.Closed[i] == 0 {
			folders, files = s.inside(out.Folders.ID[i])
		}
		for _, folder := range folders {
			add(folder, i)
		}
		for _, file := range files {
			addFile(out, file)
		}
		out.Files.N = append(out.Files.N, len(files))
	}
	if len(out.Files.ID) > limit {
		less := depthOne
		if depth == depthOne {
			less = depthNone
		}
		out = s.treeOf(folder, less, limit)
		out.Complete = false
	}
	return out
}

func addFile(t *api.TreeResponse, file *fakeFile) {
	t.Files.ID = append(t.Files.ID, file.ID)
	t.Files.Name = append(t.Files.Name, file.Name)
	t.Files.Size = append(t.Files.Size, file.SizeBytes)
	t.Files.MTime = append(t.Files.MTime, int64(file.UpdatedAt))
	t.Files.Mime = append(t.Files.Mime, len(t.Mimes))
	t.Files.Hash = append(t.Files.Hash, file.ContentHash)
	t.Files.Created = append(t.Files.Created, int64(file.CreatedAt))
	t.Mimes = append(t.Mimes, file.MimeType)
}

func (s *fakeServer) createFolder(r *http.Request) (int, any) {
	in := decode[api.CreateFolderRequest](r)
	parent := s.folders[idOf(in.ParentID)]
	if parent == nil {
		return refuse(http.StatusNotFound, "Parent folder not found")
	} else if len(in.Name) > 500 {
		return refuse(http.StatusBadRequest, "Folder name is too long")
	}
	folder, made := s.makePath(parent.ID, in.Name)
	var out api.CreateFolderResponse
	out.OK = true
	out.Folder.ID, out.Folder.Name, out.Folder.ParentID = folder.ID, folder.Name, &folder.parent
	out.CreatedFolders = made
	return http.StatusCreated, out
}

func (s *fakeServer) deleteFolder(r *http.Request) (int, any) {
	if s.trash[r.PathValue("id")] != "" {
		return s.purge(r.PathValue("id"))
	}
	folder := s.folders[r.PathValue("id")]
	if folder == nil {
		return refuse(http.StatusNotFound, "Folder not found")
	}
	folders, files := s.inside(folder.ID)
	if r.URL.Query().Get("if_empty") == "1" && len(folders)+len(files) > 0 {
		return refuse(http.StatusConflict, "Folder is not empty")
	}
	s.removeFolder(folder.ID)
	return http.StatusOK, api.DeleteFolderResponse{Response: api.Response{OK: true}, Permanent: true, Complete: true}
}

func (s *fakeServer) moveFolder(r *http.Request) (int, any) {
	in := decode[api.MoveFolderRequest](r)
	folder, parent := s.folders[r.PathValue("id")], s.folders[idOf(in.ParentID)]
	if folder == nil || parent == nil {
		return refuse(http.StatusNotFound, "Folder not found")
	}
	name := cmp.Or(in.Name, folder.Name)
	other, _ := s.named(parent.ID, name)
	if status, out := mayMove(other == folder, other != nil); status != http.StatusOK {
		return status, out
	}
	folder.parent, folder.Name = parent.ID, name
	return http.StatusOK, map[string]any{"ok": true, "name": name}
}

// mayMove returns the error for a move onto itself or something else
func mayMove(same, taken bool) (int, any) {
	if same {
		return http.StatusBadRequest, &api.Error{Message: "Already here", ErrorCode: "same_place"}
	} else if taken {
		return refuse(http.StatusConflict, "This name is taken")
	}
	return http.StatusOK, nil
}

func (s *fakeServer) deleteFile(r *http.Request) (int, any) {
	id := r.PathValue("id")
	if s.trash[id] != "" {
		return s.purge(id)
	}
	if s.files[id] == nil {
		return refuse(http.StatusNotFound, "File not found")
	}
	delete(s.files, id)
	return http.StatusOK, api.DeleteFileResponse{Response: api.Response{OK: true}, Permanent: true}
}

func (s *fakeServer) moveFile(r *http.Request) (int, any) {
	in := decode[api.MoveFileRequest](r)
	file, parent := s.files[r.PathValue("id")], s.folders[idOf(in.FolderID)]
	if file == nil || parent == nil {
		return refuse(http.StatusNotFound, "Not found")
	}
	name := cmp.Or(idOf(in.Name), file.Name)
	_, other := s.named(parent.ID, name)
	if status, out := mayMove(other == file, other != nil); status != http.StatusOK {
		return status, out
	}
	file.parent, file.Name = parent.ID, name
	return http.StatusOK, api.Response{OK: true}
}

func (s *fakeServer) setModified(r *http.Request) (int, any) {
	file := s.files[r.PathValue("id")]
	if file == nil {
		return refuse(http.StatusNotFound, "File not found")
	}
	file.UpdatedAt = float64(decode[api.SetModifiedRequest](r).ModifiedAt)
	return http.StatusOK, api.Response{OK: true}
}

func (s *fakeServer) copyFile(r *http.Request) (int, any) {
	in := decode[api.CopyFileRequest](r)
	file, parent := s.files[r.PathValue("id")], s.folders[idOf(in.FolderID)]
	if file == nil || parent == nil {
		return refuse(http.StatusNotFound, "Not found")
	}
	if _, other := s.named(parent.ID, in.Name); other != nil {
		return refuse(http.StatusConflict, "This name is taken")
	}
	copied := s.store(parent.ID, in.Name, file.content, int64(file.UpdatedAt))
	copied.CreatedAt = file.CreatedAt
	return http.StatusOK, api.CopyFileResponse{Response: api.Response{OK: true}, FileID: copied.ID, Name: in.Name}
}

func (s *fakeServer) initUpload(r *http.Request) (int, any) {
	upload := &fakeUpload{UploadInitRequest: decode[api.UploadInitRequest](r)}
	if s.folders[idOf(upload.FolderID)] == nil || (upload.FileID != nil && s.files[*upload.FileID] == nil) {
		return refuse(http.StatusNotFound, "Not found")
	}
	id := s.newID("upl")
	s.uploads[id] = upload
	upload.parts = map[int]string{}
	if !upload.SizeUnknown {
		upload.total = int((upload.FileSize + fakePartSize - 1) / fakePartSize)
	}
	return http.StatusCreated, map[string]any{"ok": true, "session_id": id, "resumable": map[string]any{
		"part_size": fakePartSize, "total_parts": upload.total, "parallel_parts": s.parallel,
	}}
}

func (s *fakeServer) uploadFile(r *http.Request) (int, any) {
	q := r.URL.Query()
	content, err := io.ReadAll(r.Body)
	if sum := sha256.Sum256(content); err != nil || r.Header.Get(clientSHA256Header) != hex.EncodeToString(sum[:]) {
		return refuse(http.StatusBadRequest, "SHA-256 differs")
	}
	var fileID *string
	if q.Has("file_id") {
		id := q.Get("file_id")
		fileID = &id
	}
	return s.uploaded(r, q.Get("folder_id"), q.Get("file_name"), fileID, string(content))
}

// settle takes the number of parts of an upload of unknown size from a request,
// and returns whether that can be
func (u *fakeUpload) settle(r *http.Request) bool {
	total, err := strconv.Atoi(r.URL.Query().Get("total_parts"))
	if err != nil {
		return true
	}
	if u.total == 0 {
		u.total = total
	}
	return u.total == total
}

func (s *fakeServer) uploadPart(r *http.Request) (int, any) {
	upload := s.uploads[r.PathValue("id")]
	n, _ := strconv.Atoi(r.PathValue("part"))
	content, err := io.ReadAll(r.Body)
	if upload == nil || err != nil {
		return refuse(http.StatusNotFound, "Upload session not found")
	}
	if !upload.settle(r) || (upload.total > 0 && n > upload.total) || len(content) > fakePartSize || (len(content) < fakePartSize && n != upload.total) {
		return refuse(http.StatusBadRequest, "Wrong size or number")
	}
	upload.parts[n] = string(content)
	return http.StatusOK, map[string]any{"ok": true, "part_number": n, "etag": fmt.Sprintf("%x", md5.Sum(content))}
}

func (s *fakeServer) completeUpload(r *http.Request) (int, any) {
	upload := s.uploads[r.PathValue("id")]
	if upload == nil {
		return refuse(http.StatusNotFound, "Upload session not found")
	}
	content := ""
	for n := range len(upload.parts) {
		content += upload.parts[n+1]
	}
	if !upload.settle(r) || len(upload.parts) != upload.total || (!upload.SizeUnknown && int64(len(content)) != upload.FileSize) {
		return refuse(http.StatusBadRequest, "Parts are missing")
	}
	return s.uploaded(r, idOf(upload.FolderID), upload.FileName, upload.FileID, content)
}

func (s *fakeServer) abortUpload(r *http.Request) (int, any) {
	delete(s.uploads, r.PathValue("id"))
	return http.StatusOK, api.Response{OK: true}
}

// uploaded stores a file that has been uploaded
func (s *fakeServer) uploaded(r *http.Request, parent, name string, fileID *string, content string) (int, any) {
	if fileID != nil && s.files[*fileID] != nil {
		parent, name = s.files[*fileID].parent, s.files[*fileID].Name
	} else if fileID != nil || s.folders[parent] == nil {
		return refuse(http.StatusNotFound, "Not found")
	}
	modTime, _ := strconv.ParseInt(r.Header.Get(sourceMTimeHeader), 10, 64)
	file := s.store(parent, name, content, modTime)
	if created, err := strconv.ParseInt(r.Header.Get(sourceCTimeHeader), 10, 64); err == nil {
		file.CreatedAt = float64(created)
	}
	var out api.UploadCompleteResponse
	out.OK = true
	out.File.ID, out.File.Name, out.File.SizeBytes, out.File.MimeType = file.ID, file.Name, file.SizeBytes, file.MimeType
	out.File.CreatedAt, out.File.ContentHash = file.CreatedAt, file.ContentHash
	return http.StatusCreated, out
}

// link returns a link to a file, which is charged for, or "" if there is no
// such file
func (s *fakeServer) link(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	file := s.files[id]
	if file == nil {
		return ""
	}
	s.charged[id]++
	s.blobs[file.ContentHash] = file.content
	return fmt.Sprintf("%s/blob/%s/%s?X-Amz-Expires=300&number=%d", s.url, id, file.ContentHash, s.charged[id])
}

func (s *fakeServer) download(w http.ResponseWriter, r *http.Request) {
	link := s.link(r.PathValue("id"))
	if link == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Location", link)
	w.WriteHeader(http.StatusFound)
}

func (s *fakeServer) downloadURLs(w http.ResponseWriter, r *http.Request) {
	files := []map[string]string{}
	for _, id := range decode[api.DownloadURLsRequest](r).FileIDs {
		if link := s.link(id); link != "" {
			files = append(files, map[string]string{"id": id, "url": link})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "files": files})
}

func (s *fakeServer) blob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	content := s.blobs[r.PathValue("version")]
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "" {
		s.t.Error("the API key was sent to the storage")
	}
	http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
}
