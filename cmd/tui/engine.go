//go:build !plan9 && !js && !aix

package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/list"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/rc"
	fssync "github.com/rclone/rclone/fs/sync"
	"github.com/rclone/rclone/fs/walk"
)

// location is a directory on a remote, or the list of remotes when
// root is empty. With search set, it is the items in dir and below
// whose names match search.
type location struct {
	root   string // remote root as passed to cache.Get, e.g. "drive:" or "/"
	dir    string // directory relative to root without leading or trailing "/"
	search string // filter text as for compileFilter
}

// remotesLocation is the list of configured remotes
var remotesLocation = location{}

func (l location) isRemotes() bool {
	return l.root == ""
}

func (l location) String() string {
	if l.isRemotes() {
		return "Remotes"
	}
	return fspath.JoinRootPath(l.root, l.dir)
}

func (l location) child(name string) location {
	return location{root: l.root, dir: path.Join(l.dir, name)}
}

// parent returns the parent directory, or the remotes list for a root.
// The parent of search results is the directory that was searched.
func (l location) parent() location {
	if l.search != "" {
		return location{root: l.root, dir: l.dir}
	}
	if l.dir == "" {
		return remotesLocation
	}
	dir := path.Dir(l.dir)
	if dir == "." {
		dir = ""
	}
	return location{root: l.root, dir: dir}
}

// contains reports whether other is l or is inside l
func (l location) contains(other location) bool {
	if l.root != other.root {
		return false
	}
	return l.dir == "" || other.dir == l.dir || strings.HasPrefix(other.dir, l.dir+"/")
}

// parseLocation turns a remote:path or a local path into a location
func parseLocation(s string) (location, error) {
	name, p, err := fspath.SplitFs(s)
	if err != nil {
		return location{}, err
	}
	if name != "" {
		root := name
		if strings.HasPrefix(p, "/") {
			root += "/"
		}
		return location{root: root, dir: strings.Trim(p, "/")}, nil
	}
	if strings.HasPrefix(p, "~") {
		home, err := os.UserHomeDir()
		if err == nil {
			p = home + p[1:]
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return location{}, err
	}
	vol := filepath.VolumeName(abs)
	rest := filepath.ToSlash(abs[len(vol):])
	return location{root: vol + "/", dir: strings.Trim(rest, "/")}, nil
}

// entry is one row in a pane
type entry struct {
	name    string
	remote  string // path relative to the root of the Fs
	isDir   bool
	size    int64 // -1 if unknown
	modTime time.Time
	obj     fs.DirEntry
	// lazyTime is set when modTime is still to be read
	lazyTime bool

	// Set for rows in the remotes list
	target     location
	remoteType string
	source     string
	desc       string
}

func (e *entry) isRemote() bool {
	return e.remoteType != "" && e.source != "local"
}

// listDir lists a directory sorted by name
func listDir(ctx context.Context, loc location) ([]entry, error) {
	if loc.isRemotes() {
		return listRemotes(), nil
	}
	f, err := cache.Get(ctx, loc.root)
	if err != nil {
		return nil, err
	}
	des, err := list.DirSorted(ctx, f, false, loc.dir)
	if err != nil {
		return nil, err
	}
	// ModTime is a network call per object on some backends, so those
	// are read later for the rows on the screen
	readModTime := !slowModTime(f)
	entries := make([]entry, 0, len(des))
	for _, de := range des {
		e := entry{
			name:   path.Base(de.Remote()),
			remote: de.Remote(),
			size:   de.Size(),
			obj:    de,
		}
		_, e.isDir = de.(fs.Directory)
		if e.isDir || readModTime {
			e.modTime = de.ModTime(ctx)
		} else {
			e.lazyTime = true
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// searchProgress is how often a search reports what it has found
const searchProgress = 250 * time.Millisecond

// searchDir finds the items below loc.dir whose names match loc.search.
// The names of the entries are paths relative to loc.dir. progress is
// called now and then with the matches so far and the number of items
// looked at.
func searchDir(ctx context.Context, loc location, progress func(found []entry, scanned int)) ([]entry, error) {
	match, err := compileFilter(loc.search)
	if err != nil {
		return nil, err
	}
	f, err := fsFor(ctx, loc)
	if err != nil {
		return nil, err
	}
	readModTime := !slowModTime(f)
	var (
		found    []entry
		scanned  int
		reported = time.Now()
	)
	err = walk.ListR(ctx, f, loc.dir, false, -1, walk.ListAll, func(des fs.DirEntries) error {
		for _, de := range des {
			scanned++
			if !match(path.Base(de.Remote())) {
				continue
			}
			e := entry{
				name:   strings.TrimPrefix(strings.TrimPrefix(de.Remote(), loc.dir), "/"),
				remote: de.Remote(),
				size:   de.Size(),
				obj:    de,
			}
			_, e.isDir = de.(fs.Directory)
			if e.isDir || readModTime {
				e.modTime = de.ModTime(ctx)
			} else {
				e.lazyTime = true
			}
			found = append(found, e)
		}
		if time.Since(reported) > searchProgress {
			reported = time.Now()
			progress(append([]entry(nil), found...), scanned)
		}
		return nil
	})
	return found, err
}

// slowModTime reports whether reading the modification time of each
// object costs a network call
var slowModTime = func(f fs.Fs) bool {
	return f.Features().SlowModTime
}

// readModTimes reads the modification times of entries, a few at once
func readModTimes(ctx context.Context, entries []entry) map[string]time.Time {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]time.Time{}
	)
	tokens := make(chan struct{}, 8)
	for _, e := range entries {
		wg.Add(1)
		tokens <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-tokens }()
			t := e.obj.ModTime(ctx)
			mu.Lock()
			out[e.name] = t
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// listRemotes lists the configured remotes and the local disk
func listRemotes() []entry {
	var entries []entry
	for _, r := range config.GetRemotes() {
		entries = append(entries, entry{
			name:       r.Name + ":",
			isDir:      true,
			size:       -1,
			target:     location{root: r.Name + ":"},
			remoteType: r.Type,
			source:     r.Source,
			desc:       r.Description,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	local := func(name, p string) {
		loc, err := parseLocation(p)
		if err != nil {
			return
		}
		entries = append(entries, entry{
			name:       name,
			isDir:      true,
			size:       -1,
			target:     loc,
			remoteType: "local",
			source:     "local",
			desc:       loc.String(),
		})
	}
	if home, err := os.UserHomeDir(); err == nil {
		local("~ (home)", home)
	}
	if wd, err := os.Getwd(); err == nil {
		local(". (current directory)", wd)
		if runtime.GOOS != "windows" {
			local("/ (local disk)", "/")
		}
	}
	for _, d := range windowsDrives(runtime.GOOS, driveExists) {
		local(d+` (drive)`, d+`\`)
	}
	return entries
}

// windowsDrives lists the drive letters that exist, such as "C:"
func windowsDrives(goos string, exists func(root string) bool) []string {
	if goos != "windows" {
		return nil
	}
	var out []string
	for c := 'A'; c <= 'Z'; c++ {
		d := string(c) + ":"
		if exists(d + `\`) {
			out = append(out, d)
		}
	}
	return out
}

func driveExists(root string) bool {
	_, err := os.Stat(root)
	return err == nil
}

// fsFor returns the Fs at the root of loc
func fsFor(ctx context.Context, loc location) (fs.Fs, error) {
	return cache.Get(ctx, loc.root)
}

// fsAt returns an Fs rooted at loc itself
func fsAt(ctx context.Context, loc location) (fs.Fs, error) {
	f, err := cache.Get(ctx, loc.String())
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("%s is a file", loc)
	}
	return f, err
}

// transferOpt holds the options of a copy or a move
type transferOpt struct {
	move      bool
	emptyDirs bool
	pattern   string              // copy only files matching this, if set
	skipFiles map[string]bool     // selected files not to copy
	skipIn    map[string][]string // paths not to copy inside selected directories
}

// escapeGlob makes s match only itself in a filter rule
func escapeGlob(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`*?[]{}\`, r) {
			sb.WriteRune('\\')
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// withRules adds filter rules to the filters in ctx: first the paths to
// skip, then the pattern of files to copy
func withRules(ctx context.Context, skips []string, pattern string) (context.Context, error) {
	if len(skips) == 0 && pattern == "" {
		return ctx, nil
	}
	opt := filter.GetConfig(ctx).Opt
	rules := append([]string(nil), opt.FilterRule...)
	for _, skip := range skips {
		rules = append(rules, "- /"+escapeGlob(skip))
	}
	if pattern != "" {
		rules = append(rules, "+ "+pattern, "- /**")
	}
	opt.FilterRule = rules
	fi, err := filter.NewFilter(&opt)
	if err != nil {
		return ctx, err
	}
	return filter.ReplaceConfig(ctx, fi), nil
}

// transferItems copies or moves items from src into the directory dst
func transferItems(ctx context.Context, src location, items []entry, dst location, opt transferOpt) error {
	fsrc, err := fsFor(ctx, src)
	if err != nil {
		return err
	}
	fdst, err := fsFor(ctx, dst)
	if err != nil {
		return err
	}
	fileCtx, err := withRules(ctx, nil, opt.pattern)
	if err != nil {
		return err
	}
	fi := filter.GetConfig(fileCtx)
	var errs []error
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case item.isDir:
			var dirCtx context.Context
			dirCtx, err = withRules(ctx, opt.skipIn[item.name], opt.pattern)
			if err == nil {
				err = transferDir(dirCtx, src.child(item.name), dst.child(item.name), opt)
			}
		case opt.skipFiles[item.name]:
			continue
		case opt.pattern != "" && !fi.Include(item.name, item.size, item.modTime, nil):
			continue
		case opt.move:
			err = operations.MoveFile(fileCtx, fdst, fsrc, path.Join(dst.dir, item.name), item.remote)
		default:
			err = operations.CopyFile(fileCtx, fdst, fsrc, path.Join(dst.dir, item.name), item.remote)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", item.name, err))
		}
	}
	return errors.Join(errs...)
}

// conflict is a file that exists in the destination and differs
type conflict struct {
	item     string // name of the selected item
	rel      string // path inside a selected directory, "" for a file
	src, dst fs.DirEntry
}

// findConflicts does a dry run of the copy and returns the files that
// would replace a different file in the destination
func findConflicts(ctx context.Context, src location, items []entry, dst location, opt transferOpt) ([]conflict, error) {
	var (
		mu  sync.Mutex
		out []conflict
	)
	for _, item := range items {
		itemCtx, ci := fs.AddConfig(ctx)
		ci.DryRun = true
		item := item
		itemCtx = operations.WithLogger(itemCtx, func(ctx context.Context, sigil operations.Sigil, s, d fs.DirEntry, err error) {
			if sigil != operations.Differ || err != nil || d == nil {
				return
			}
			c := conflict{item: item.name, src: s, dst: d}
			if item.isDir {
				c.rel = d.Remote()
			}
			mu.Lock()
			out = append(out, c)
			mu.Unlock()
		})
		check := transferOpt{emptyDirs: opt.emptyDirs, pattern: opt.pattern}
		if err := transferItems(itemCtx, src, []entry{item}, dst, check); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return path.Join(out[i].item, out[i].rel) < path.Join(out[j].item, out[j].rel)
	})
	return out, nil
}

func transferDir(ctx context.Context, src, dst location, opt transferOpt) error {
	fsrc, err := fsAt(ctx, src)
	if err != nil {
		return err
	}
	fdst, err := fsAt(ctx, dst)
	if err != nil {
		return err
	}
	if opt.move {
		return fssync.MoveDir(ctx, fdst, fsrc, true, opt.emptyDirs)
	}
	return fssync.CopyDir(ctx, fdst, fsrc, opt.emptyDirs)
}

// freeSpace returns the free space of the remote of loc, or "" if unknown
func freeSpace(ctx context.Context, loc location) string {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return ""
	}
	doAbout := f.Features().About
	if doAbout == nil {
		return ""
	}
	u, err := doAbout(ctx)
	if err != nil || u.Free == nil {
		return ""
	}
	return sizeText(*u.Free)
}

// deleteItems deletes files and purges directories
func deleteItems(ctx context.Context, loc location, items []entry) error {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return err
	}
	var errs []error
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if item.isDir {
			err = operations.Purge(ctx, f, item.remote)
		} else if o, ok := item.obj.(fs.Object); ok {
			err = operations.DeleteFile(ctx, o)
		} else {
			err = fmt.Errorf("not a file")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", item.name, err))
		}
	}
	return errors.Join(errs...)
}

func makeDir(ctx context.Context, loc location, name string) error {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return err
	}
	return operations.Mkdir(ctx, f, path.Join(loc.dir, name))
}

// renameItem renames item inside loc. newName may contain "/".
func renameItem(ctx context.Context, loc location, item entry, newName string) error {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return err
	}
	newRemote := path.Join(loc.dir, newName)
	if item.isDir {
		return operations.DirMove(ctx, f, item.remote, newRemote)
	}
	return operations.MoveFile(ctx, f, f, newRemote, item.remote)
}

// syncPlan describes what a sync would change
type syncPlan struct {
	mu          sync.Mutex
	copies      int
	copyBytes   int64
	updates     int
	updateBytes int64
	deletes     []string
	deleteBytes int64
	errors      int
}

func (p *syncPlan) log(ctx context.Context, sigil operations.Sigil, src, dst fs.DirEntry, err error) {
	if errors.Is(err, fs.ErrorIsDir) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch sigil {
	case operations.MissingOnDst:
		p.copies++
		p.copyBytes += max(src.Size(), 0)
	case operations.Differ:
		p.updates++
		p.updateBytes += max(src.Size(), 0)
	case operations.MissingOnSrc:
		p.deletes = append(p.deletes, dst.Remote())
		p.deleteBytes += max(dst.Size(), 0)
	case operations.TransferError:
		p.errors++
	}
}

func (p *syncPlan) empty() bool {
	return p.copies == 0 && p.updates == 0 && len(p.deletes) == 0
}

// syncDirs makes dst the same as src. With a plan it only does a dry
// run and records the changes in the plan.
func syncDirs(ctx context.Context, src, dst location, plan *syncPlan) error {
	fsrc, err := fsAt(ctx, src)
	if err != nil {
		return err
	}
	fdst, err := fsAt(ctx, dst)
	if err != nil {
		return err
	}
	if plan != nil {
		var ci *fs.ConfigInfo
		ctx, ci = fs.AddConfig(ctx)
		ci.DryRun = true
		ctx = operations.WithLogger(ctx, plan.log)
	}
	return fssync.Sync(ctx, fdst, fsrc, true)
}

// checkResult holds the output of a check
type checkResult struct {
	missingOnSrc, missingOnDst, differ, errs bytes.Buffer
}

func checkDirs(ctx context.Context, src, dst location, res *checkResult) error {
	fsrc, err := fsAt(ctx, src)
	if err != nil {
		return err
	}
	fdst, err := fsAt(ctx, dst)
	if err != nil {
		return err
	}
	return operations.Check(ctx, &operations.CheckOpt{
		Fsrc:         fsrc,
		Fdst:         fdst,
		MissingOnSrc: &res.missingOnSrc,
		MissingOnDst: &res.missingOnDst,
		Differ:       &res.differ,
		Error:        &res.errs,
	})
}

func removeEmptyDirs(ctx context.Context, loc location) error {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return err
	}
	return operations.Rmdirs(ctx, f, loc.dir, true)
}

func cleanUp(ctx context.Context, loc location) error {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return err
	}
	return operations.CleanUp(ctx, f)
}

func publicLink(ctx context.Context, loc location, item entry) (string, error) {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return "", err
	}
	return operations.PublicLink(ctx, f, item.remote, fs.DurationOff, false)
}

// infoLines describes an item, a remote, or the directory itself
func infoLines(ctx context.Context, loc location, item *entry) ([]string, error) {
	var lines []string
	add := func(k, v string) {
		lines = append(lines, fmt.Sprintf("%-14s %s", k+":", v))
	}
	if item != nil && item.remoteType != "" {
		add("Name", item.name)
		add("Type", item.remoteType)
		if item.source != "local" {
			add("Source", item.source)
		}
		if item.desc != "" {
			add("Description", item.desc)
		}
		lines = append(lines, "")
		usage, err := about(ctx, item.target)
		if err != nil {
			add("Quota", err.Error())
		} else {
			lines = append(lines, usage...)
		}
		return lines, nil
	}
	f, err := fsFor(ctx, loc)
	if err != nil {
		return nil, err
	}
	if item == nil {
		add("Location", loc.String())
		add("Backend", f.String())
		add("Hashes", f.Hashes().String())
		add("Precision", f.Precision().String())
		lines = append(lines, "")
		usage, err := about(ctx, loc)
		if err != nil {
			add("Quota", err.Error())
		} else {
			lines = append(lines, usage...)
		}
		return lines, nil
	}
	add("Name", item.name)
	add("Path", loc.child(item.name).String())
	if item.isDir {
		add("Type", "directory")
		sub, err := fsAt(ctx, loc.child(item.name))
		if err != nil {
			return lines, err
		}
		objects, size, sizeless, err := operations.Count(ctx, sub)
		if err != nil {
			add("Size", err.Error())
		} else {
			add("Files", fmt.Sprint(objects))
			add("Size", sizeText(size)+fmt.Sprintf(" (%d bytes)", size))
			if sizeless > 0 {
				add("Unknown size", fmt.Sprintf("%d files", sizeless))
			}
		}
		return lines, nil
	}
	add("Type", "file")
	add("Size", sizeText(item.size)+fmt.Sprintf(" (%d bytes)", item.size))
	add("Modified", item.obj.ModTime(ctx).Local().Format("2006-01-02 15:04:05 MST"))
	add("MIME type", fs.MimeType(ctx, item.obj))
	if o, ok := item.obj.(fs.Object); ok {
		for _, ht := range f.Hashes().Array() {
			sum, err := o.Hash(ctx, ht)
			if err != nil {
				sum = err.Error()
			} else if sum == "" {
				sum = "-"
			}
			add(ht.String(), sum)
		}
	}
	meta, err := fs.GetMetadata(ctx, item.obj)
	if err == nil && len(meta) > 0 {
		lines = append(lines, "", "Metadata")
		keys := make([]string, 0, len(meta))
		for k := range meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			lines = append(lines, fmt.Sprintf("  %-12s %s", k+":", meta[k]))
		}
	}
	return lines, nil
}

func about(ctx context.Context, loc location) ([]string, error) {
	f, err := fsFor(ctx, loc)
	if err != nil {
		return nil, err
	}
	doAbout := f.Features().About
	if doAbout == nil {
		return nil, errors.New("not supported by this backend")
	}
	u, err := doAbout(ctx)
	if err != nil {
		return nil, err
	}
	var lines []string
	add := func(k string, v *int64, isCount bool) {
		if v == nil {
			return
		}
		s := sizeText(*v)
		if isCount {
			s = fmt.Sprint(*v)
		}
		lines = append(lines, fmt.Sprintf("%-14s %s", k+":", s))
	}
	add("Total", u.Total, false)
	add("Used", u.Used, false)
	add("Free", u.Free, false)
	add("Trashed", u.Trashed, false)
	add("Other", u.Other, false)
	add("Objects", u.Objects, true)
	return lines, nil
}

// previewSize is how much of a file is read for a preview
const previewSize = 64 * 1024

// readPreview returns the start of a text file
func readPreview(ctx context.Context, item entry) (string, error) {
	o, ok := item.obj.(fs.Object)
	if !ok {
		return "", errors.New("not a file")
	}
	in, err := o.Open(ctx, &fs.RangeOption{Start: 0, End: previewSize - 1})
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	data, err := io.ReadAll(io.LimitReader(in, previewSize))
	if err != nil {
		return "", err
	}
	// A cut multi-byte character at the end is not binary data
	check := data
	for i := 0; i < utf8.UTFMax && len(check) > 0 && !utf8.Valid(check); i++ {
		check = check[:len(check)-1]
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(check) {
		return "", errors.New("this looks like a binary file")
	}
	text := strings.ReplaceAll(string(check), "\t", "    ")
	if o.Size() > int64(len(data)) {
		text += fmt.Sprintf("\n\n[first %s of %s shown]", sizeText(int64(len(data))), sizeText(o.Size()))
	}
	return text, nil
}

// completePath finishes a remote name or a directory name in value. It
// returns the new value and, when more than one name fits, the names.
func completePath(ctx context.Context, value string) (string, []string) {
	if value == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home + "/", nil
		}
	}
	isPath := strings.ContainsAny(value, ":/"+string(filepath.Separator)) || strings.HasPrefix(value, "~") || strings.HasPrefix(value, ".")
	if !isPath {
		var names []string
		for _, r := range config.GetRemotes() {
			if strings.HasPrefix(r.Name, value) {
				names = append(names, r.Name+":")
			}
		}
		return completeFrom(value, names, "")
	}
	cut := strings.LastIndexAny(value, ":/"+string(filepath.Separator))
	dir, start := value[:cut+1], value[cut+1:]
	listAt := dir
	if listAt == "" {
		listAt = "."
	}
	loc, err := parseLocation(listAt)
	if err != nil {
		return value, nil
	}
	entries, err := listDir(ctx, loc)
	if err != nil {
		return value, nil
	}
	var names []string
	for _, e := range entries {
		if e.isDir && strings.HasPrefix(strings.ToLower(e.name), strings.ToLower(start)) {
			names = append(names, dir+e.name+"/")
		}
	}
	return completeFrom(value, names, dir)
}

// completeFrom picks the longest common start of the names. The names
// shown have dir removed.
func completeFrom(value string, names []string, dir string) (string, []string) {
	switch len(names) {
	case 0:
		return value, nil
	case 1:
		return names[0], nil
	}
	prefix := []rune(names[0])
	for _, n := range names[1:] {
		for !strings.HasPrefix(n, string(prefix)) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	if len(string(prefix)) < len(value) {
		prefix = []rune(value)
	}
	shown := make([]string, len(names))
	for i, n := range names {
		shown[i] = strings.TrimPrefix(n, dir)
	}
	return string(prefix), shown
}

// renameRemote renames a remote in the config file
func renameRemote(oldName, newName string) error {
	if err := checkNewRemoteName(newName); err != nil {
		return err
	}
	data := config.LoadedData()
	if !data.HasSection(oldName) {
		return fmt.Errorf("remote %q is not in the config file", oldName)
	}
	for _, k := range data.GetKeyList(oldName) {
		v, _ := data.GetValue(oldName, k)
		data.SetValue(newName, k, v)
	}
	data.DeleteSection(oldName)
	config.SaveConfig()
	return nil
}

func checkNewRemoteName(name string) error {
	if name == "" {
		return errors.New("the name can't be empty")
	}
	if err := fspath.CheckConfigName(name); err != nil {
		return err
	}
	if config.LoadedData().HasSection(name) {
		return fmt.Errorf("remote %q already exists", name)
	}
	return nil
}

// backendTypes returns the backends that can be configured
func backendTypes() []*fs.RegInfo {
	var out []*fs.RegInfo
	for _, ri := range fs.Registry {
		if ri.Hide {
			continue
		}
		out = append(out, ri)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// callRc runs an rc call in process
func callRc(ctx context.Context, name string, in rc.Params) (rc.Params, error) {
	call := rc.Calls.Get(name)
	if call == nil {
		return nil, fmt.Errorf("rc call %q not found", name)
	}
	if in == nil {
		in = rc.Params{}
	}
	return call.Fn(ctx, in)
}

// sizeText shows a size with at most one decimal, e.g. "3.1 MiB"
func sizeText(n int64) string {
	if n < 0 {
		return "-"
	}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	unit := ""
	for _, u := range units {
		v /= 1024
		unit = u
		if v < 1024 {
			break
		}
	}
	if v < 99.95 {
		return fmt.Sprintf("%.1f %s", v, unit)
	}
	return fmt.Sprintf("%.0f %s", v, unit)
}
