package gitannex

import (
	"cmp"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"
)

// importHashes are the hashes to make keys from, in order of preference, and
// the git-annex backends which use them.
var importHashes = []struct {
	hashType hash.Type
	backend  string
}{
	{hash.MD5, "MD5E"},
	{hash.SHA256, "SHA256E"},
	{hash.SHA1, "SHA1E"},
}

// importer presents the files on f as a tree for git-annex to import.
type importer struct {
	f      fs.Fs
	limits extensionLimits

	// The last listing, for finding files by name on remotes which can have
	// duplicate files.
	items map[string]importItem
}

// importItem is a file in the imported tree.
type importItem struct {
	obj fs.Object
	// key is the git-annex key for the content of obj. It doubles as the
	// content identifier since it changes when the content does.
	key string
}

// list returns the tree to import, indexed by file name.
func (im *importer) list(ctx context.Context) (map[string]importItem, error) {
	stats := accounting.Stats(ctx)
	errorsBefore := stats.GetErrors()
	objs, _, err := walk.GetAll(ctx, im.f, "", false, -1)
	if err != nil {
		return nil, err
	}
	// Some backends only count an error when they can't read a directory.
	if stats.GetErrors() != errorsBefore {
		return nil, fmt.Errorf("incomplete listing: %v", stats.GetLastError())
	}

	groups := map[string][]fs.Object{}
	taken := map[string]bool{} // names which can't be given to duplicates
	dirs := map[string]bool{}
	for _, o := range objs {
		name := o.Remote()
		if !o.Storable() {
			continue
		}
		if strings.ContainsAny(name, "\r\n") {
			fs.Logf(o, "Not importing file with a line break in its name")
			continue
		}
		groups[name] = append(groups[name], o)
		taken[name] = true
		for dir := path.Dir(name); !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
			taken[dir] = true
		}
	}

	items := make(map[string]importItem, len(groups))
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		group := groups[name]
		if len(group) > 1 {
			if err := sortOldestFirst(ctx, group); err != nil {
				return nil, err
			}
		}
		// A git tree can't have a file with the same name as a directory.
		nameFree := !dirs[name]
		seen := map[string]bool{}
		for _, o := range group {
			// Leaving out a file which can't be read would look like it had been
			// deleted, so this has to fail.
			key, err := im.key(ctx, o, name)
			if err != nil {
				return nil, err
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			if nameFree {
				nameFree = false
				items[name] = importItem{o, key}
				continue
			}
			newName := im.uniqueName(o, taken)
			if newName == "" {
				fs.Logf(o, "Not importing file as its name is in use by another file or directory")
				continue
			}
			taken[newName] = true
			key, err = im.key(ctx, o, newName)
			if err != nil {
				return nil, err
			}
			items[newName] = importItem{o, key}
		}
	}

	im.items = items
	return items, nil
}

// find returns the object which has the given name in the imported tree, or
// fs.ErrorObjectNotFound.
func (im *importer) find(ctx context.Context, name string) (fs.Object, error) {
	if !im.f.Features().DuplicateFiles {
		return im.f.NewObject(ctx, name)
	}
	if im.items == nil {
		if _, err := im.list(ctx); err != nil {
			return nil, err
		}
	}
	item, found := im.items[name]
	if !found {
		return nil, fs.ErrorObjectNotFound
	}
	return item.obj, nil
}

// key returns the git-annex key for the content of o when it is called name in
// the imported tree.
//
// This only uses information about o, without reading it, unless that's how
// the backend makes hashes.
func (im *importer) key(ctx context.Context, o fs.Object, name string) (string, error) {
	ext := im.limits.extension(name)
	sizeField := ""
	if size := o.Size(); size >= 0 {
		sizeField = fmt.Sprintf("-s%d", size)
		for _, h := range importHashes {
			if !im.f.Hashes().Contains(h.hashType) {
				continue
			}
			sum, err := o.Hash(ctx, h.hashType)
			if err != nil {
				return "", fmt.Errorf("failed to read hash of %q: %w", o.Remote(), err)
			}
			if sum != "" {
				return h.backend + sizeField + "--" + sum + ext, nil
			}
		}
	}
	// WORM keys are for content that can't be verified, so also suit exported
	// documents which can be different each time they are read.
	id := objectID(o)
	if id == "" {
		id = fmt.Sprintf("%x", md5.Sum([]byte(o.Remote())))
	}
	return fmt.Sprintf("WORM%s--%s-%d%s", sizeField, id, o.ModTime(ctx).UnixMilli(), ext), nil
}

// uniqueName returns a name for o which isn't in taken, made from its ID so
// that it stays the same. It returns "" if there isn't one.
func (im *importer) uniqueName(o fs.Object, taken map[string]bool) string {
	if !im.f.Features().DuplicateFiles {
		return "" // find looks up the original name
	}
	id := objectID(o)
	for n := min(8, len(id)); n > 0 && n <= len(id); n++ {
		name := im.limits.addSuffix(o.Remote(), "_rclone+"+id[:n])
		if !taken[name] {
			return name
		}
	}
	return ""
}

var unsafeInID = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// objectID returns the ID of o in a form that's safe to use in file names and
// keys, or "" if it doesn't have one.
func objectID(o fs.Object) string {
	do, ok := o.(fs.IDer)
	if !ok {
		return ""
	}
	// The ID of a Google Drive shortcut is that of its target, then a tab,
	// then its own.
	id, _, _ := strings.Cut(do.ID(), "\t")
	return unsafeInID.ReplaceAllString(id, "_")
}

// sortOldestFirst sorts objs by creation time, or by modification time for
// those which don't have one.
func sortOldestFirst(ctx context.Context, objs []fs.Object) error {
	created := map[fs.Object]time.Time{}
	for _, o := range objs {
		metadata, err := fs.GetMetadata(ctx, o)
		if err != nil {
			return fmt.Errorf("failed to read metadata of %q: %w", o.Remote(), err)
		}
		created[o], err = time.Parse(time.RFC3339, metadata["btime"])
		if err != nil {
			created[o] = o.ModTime(ctx)
		}
	}
	slices.SortStableFunc(objs, func(a, b fs.Object) int {
		return cmp.Or(created[a].Compare(created[b]), cmp.Compare(objectID(a), objectID(b)))
	})
	return nil
}

// getImporter returns the importer for the configured remote.
func (s *server) getImporter(ctx context.Context) (*importer, error) {
	if s.importer != nil {
		return s.importer, nil
	}
	if err := s.queryConfigs(); err != nil {
		return nil, fmt.Errorf("failed to get configs: %w", err)
	}
	if err := validateRemoteName(s.configRcloneRemoteName, s.allowConnectionStrings); err != nil {
		return nil, err
	}
	prefix := s.configPrefix
	if s.configPrefixIsDefault {
		prefix = ""
	}
	remoteFsString, err := buildFsString(nil, layoutModeNodir, "", s.configRcloneRemoteName, prefix)
	if err != nil {
		return nil, err
	}
	f, err := cache.Get(ctx, remoteFsString)
	if err != nil {
		return nil, fmt.Errorf("failed to get remote fs: %w", err)
	}

	s.sendMsg("GETGITDIR")
	message, err := s.getMsg()
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, errors.New("no response to GETGITDIR")
	}
	if keyword, err := message.nextSpaceDelimitedParameter(); err != nil || keyword != "VALUE" {
		return nil, fmt.Errorf("failed to parse git directory: %s %s", keyword, message.line)
	}

	s.importer = &importer{f: f, limits: readExtensionLimits(message.finalParameter())}
	return s.importer, nil
}

// Git-annex wants the files to import. Nothing is sent until the listing is
// complete, as git-annex would take files missing from it as deleted.
func (s *server) handleListImportableContents(ctx context.Context) {
	im, err := s.getImporter(ctx)
	var items map[string]importItem
	if err == nil {
		items, err = im.list(ctx)
	}
	if err != nil {
		s.sendMsg("LISTIMPORTABLECONTENTS-FAILURE " + singleLine(err))
		return
	}
	for _, name := range slices.Sorted(maps.Keys(items)) {
		item := items[name]
		s.sendMsg(fmt.Sprintf("IMPORTABLECONTENT %d %s", item.obj.Size(), name))
		s.sendMsg("IMPORTABLECONTENTIDENTIFIER " + item.key)
	}
	s.sendMsg("LISTIMPORTABLECONTENTS-SUCCESS")
}

// Git-annex wants the key for a file it was told about by
// handleListImportableContents.
func (s *server) handleImportKey(message *messageParser) {
	_, err := message.nextSpaceDelimitedParameter() // size
	key := message.finalParameter()
	if err != nil || key == "" {
		s.sendMsg("IMPORTKEY-FAILURE failed to parse content identifier")
		return
	}
	s.sendMsg("IMPORTKEY-SUCCESS " + key)
}

// Git-annex wants the content of the file named by the last IMPORT.
func (s *server) handleRetrieveImport(ctx context.Context, message *messageParser) {
	if err := s.retrieveImport(ctx, message.finalParameter()); err != nil {
		s.sendMsg("RETRIEVEIMPORT-FAILURE " + singleLine(err))
		return
	}
	s.sendMsg("RETRIEVEIMPORT-SUCCESS")
}

func (s *server) retrieveImport(ctx context.Context, file string) error {
	if file == "" {
		return errors.New("failed to parse file path")
	}
	im, err := s.getImporter(ctx)
	if err != nil {
		return err
	}
	o, err := im.find(ctx, s.importName)
	if err != nil {
		return err
	}
	localFs, err := cache.Get(ctx, filepath.Dir(file))
	if err != nil {
		return fmt.Errorf("failed to get local fs: %w", err)
	}
	_, err = operations.Copy(ctx, localFs, nil, filepath.Base(file), o)
	return err
}

// Git-annex wants to know if the file named by the last IMPORT still has the
// content of a key.
func (s *server) handleCheckPresentImport(ctx context.Context, message *messageParser) {
	key := message.finalParameter()
	present, err := s.checkPresentImport(ctx, key)
	switch {
	case err != nil:
		s.sendMsg(fmt.Sprintf("CHECKPRESENT-UNKNOWN %s %s", key, singleLine(err)))
	case present:
		s.sendMsg("CHECKPRESENT-SUCCESS " + key)
	default:
		s.sendMsg("CHECKPRESENT-FAILURE " + key)
	}
}

func (s *server) checkPresentImport(ctx context.Context, key string) (bool, error) {
	im, err := s.getImporter(ctx)
	if err != nil {
		return false, err
	}
	o, err := im.find(ctx, s.importName)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorIsDir) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	currentKey, err := im.key(ctx, o, s.importName)
	return currentKey == key, err
}

// singleLine returns the message of err without line breaks, which would end
// the protocol message it is sent in.
func singleLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
