// Package vfs provides a virtual filing system layer over rclone's
// native objects.
//
// It attempts to behave in a similar way to Go's filing system
// manipulation code in the os package.  The same named function
// should behave in an identical fashion.  The objects also obey Go's
// standard interfaces.
//
// Note that paths don't start or end with /, so the root directory
// may be referred to as "".  However Stat strips slashes so you can
// use paths with slashes in.
//
// # It also includes directory caching
//
// The vfs package returns Error values to signal precisely which
// error conditions have occurred.  It may also return general errors
// it receives.  It tries to use os Error values (e.g. os.ErrExist)
// where possible.
//
//go:generate sh -c "go run make_open_tests.go | gofmt > open_test.go"
package vfs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"slices"

	"github.com/go-git/go-billy/v5"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fs/walk"
	"github.com/rclone/rclone/vfs/vfscache"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
	"github.com/rclone/rclone/vfs/vfscommon"
)

//go:embed vfs.md
var help string

// Help returns the help string cleaned up to simplify appending
func Help() string {
	return strings.TrimSpace(help) + "\n\n"
}

// Node represents either a directory (*Dir) or a file (*File)
type Node interface {
	os.FileInfo
	IsFile() bool
	Inode() uint64
	SetModTime(modTime time.Time) error
	Sync() error
	Remove() error
	RemoveAll() error
	DirEntry() fs.DirEntry
	VFS() *VFS
	Open(flags int) (Handle, error)
	Truncate(size int64) error
	Path() string
	SetSys(any)
	Aux(owner any) any
	SetAux(owner, value any)
	UID() uint32
	GID() uint32
}

// Check interfaces
var (
	_ Node = (*File)(nil)
	_ Node = (*Dir)(nil)
)

// Nodes is a slice of Node
type Nodes []Node

// Sort functions
func (ns Nodes) Len() int           { return len(ns) }
func (ns Nodes) Swap(i, j int)      { ns[i], ns[j] = ns[j], ns[i] }
func (ns Nodes) Less(i, j int) bool { return ns[i].Path() < ns[j].Path() }

// Noder represents something which can return a node
type Noder interface {
	fmt.Stringer
	Node() Node
}

// Check interfaces
var (
	_ Noder = (*File)(nil)
	_ Noder = (*Dir)(nil)
	_ Noder = (*ReadFileHandle)(nil)
	_ Noder = (*WriteFileHandle)(nil)
	_ Noder = (*RWFileHandle)(nil)
	_ Noder = (*DirHandle)(nil)
)

// OsFiler is the methods on *os.File
type OsFiler interface {
	Chdir() error
	Chmod(mode os.FileMode) error
	Chown(uid, gid int) error
	Close() error
	Fd() uintptr
	Name() string
	Read(b []byte) (n int, err error)
	ReadAt(b []byte, off int64) (n int, err error)
	Readdir(n int) ([]os.FileInfo, error)
	Readdirnames(n int) (names []string, err error)
	Seek(offset int64, whence int) (ret int64, err error)
	Stat() (os.FileInfo, error)
	Sync() error
	Truncate(size int64) error
	Write(b []byte) (n int, err error)
	WriteAt(b []byte, off int64) (n int, err error)
	WriteString(s string) (n int, err error)
}

// Handle is the interface satisfied by open files or directories.
// It is the methods on *os.File, plus a few more useful for FUSE
// filingsystems.  Not all of them are supported.
type Handle interface {
	OsFiler
	// Additional methods useful for FUSE filesystems
	Flush() error
	Release() error
	Node() Node
	//	Size() int64
	Lock() error
	Unlock() error
}

// baseHandle implements all the missing methods
type baseHandle struct{}

func (h baseHandle) Chdir() error                                         { return ENOSYS }
func (h baseHandle) Chmod(mode os.FileMode) error                         { return ENOSYS }
func (h baseHandle) Chown(uid, gid int) error                             { return ENOSYS }
func (h baseHandle) Close() error                                         { return ENOSYS }
func (h baseHandle) Fd() uintptr                                          { return 0 }
func (h baseHandle) Name() string                                         { return "" }
func (h baseHandle) Read(b []byte) (n int, err error)                     { return 0, ENOSYS }
func (h baseHandle) ReadAt(b []byte, off int64) (n int, err error)        { return 0, ENOSYS }
func (h baseHandle) Readdir(n int) ([]os.FileInfo, error)                 { return nil, ENOSYS }
func (h baseHandle) Readdirnames(n int) (names []string, err error)       { return nil, ENOSYS }
func (h baseHandle) Seek(offset int64, whence int) (ret int64, err error) { return 0, ENOSYS }
func (h baseHandle) Stat() (os.FileInfo, error)                           { return nil, ENOSYS }
func (h baseHandle) Sync() error                                          { return nil }
func (h baseHandle) Truncate(size int64) error                            { return ENOSYS }
func (h baseHandle) Write(b []byte) (n int, err error)                    { return 0, ENOSYS }
func (h baseHandle) WriteAt(b []byte, off int64) (n int, err error)       { return 0, ENOSYS }
func (h baseHandle) WriteString(s string) (n int, err error)              { return 0, ENOSYS }
func (h baseHandle) Flush() (err error)                                   { return ENOSYS }
func (h baseHandle) Release() (err error)                                 { return ENOSYS }
func (h baseHandle) Node() Node                                           { return nil }
func (h baseHandle) Unlock() error                                        { return os.ErrInvalid }
func (h baseHandle) Lock() error                                          { return os.ErrInvalid }

//func (h baseHandle) Size() int64                                          { return 0 }

// Check interfaces
var (
	_ OsFiler    = (*os.File)(nil)
	_ Handle     = (*baseHandle)(nil)
	_ Handle     = (*ReadFileHandle)(nil)
	_ Handle     = (*WriteFileHandle)(nil)
	_ Handle     = (*DirHandle)(nil)
	_ billy.File = (Handle)(nil)
)

// VFS represents the top level filing system
type VFS struct {
	f           fs.Fs
	ctx         context.Context
	root        *Dir
	Opt         vfscommon.Options
	cache       *vfscache.Cache
	permWB      *writeback.WriteBack // holds permission metadata for writeback
	cancel      context.CancelFunc
	cancelCache context.CancelFunc

	// pending POSIX permission changes buffered for writeback, keyed by
	// remote path so they survive the directory cache being re-read (a
	// node can be recreated by a re-stat, so the pending state must not
	// live on the node itself)
	permMu      sync.Mutex
	pendingPerm map[string]fs.Metadata      // remote path → pending permission keys
	permHandles map[string]writeback.Handle // remote path → writeback queue handle
	usageMu     sync.Mutex
	usageTime   time.Time
	usage       *fs.Usage
	pollMu      sync.Mutex
	pollChan    chan time.Duration
	inUse       atomic.Int32 // count of number of opens
}

// Keep track of active VFS keyed on fs.ConfigString(f)
var (
	activeMu sync.Mutex
	active   = map[string][]*VFS{}
)

// New creates a new VFS and root directory.  If opt is nil, then
// DefaultOpt will be used.
//
// The ctx passed in is not used for cancellation but is used to find
// the config in the context (if any) and filter config in the context
// (if any).
func New(ctx context.Context, f fs.Fs, opt *vfscommon.Options) *VFS {
	fsDir := fs.NewDir("", time.Now())
	// Strip the ctx of any cancellation but copy the config across
	newCtx := context.Background()
	newCtx = fs.CopyConfig(newCtx, ctx)
	newCtx = filter.CopyConfig(newCtx, ctx)
	ctx, cancel := context.WithCancel(newCtx)
	vfs := &VFS{
		f:      f,
		ctx:    ctx,
		cancel: cancel,
	}
	vfs.inUse.Store(1)

	// Make a copy of the options
	if opt != nil {
		vfs.Opt = *opt
	} else {
		vfs.Opt = vfscommon.Opt
	}

	// Fill out anything else
	vfs.Opt.Init(ctx)

	// Find a VFS with the same name and options and return it if possible
	activeMu.Lock()
	defer activeMu.Unlock()
	configName := fs.ConfigString(f)
	for _, activeVFS := range active[configName] {
		// A VFS whose last reference has gone is being shut down
		// but may not have removed itself from the cache yet.
		if vfs.Opt == activeVFS.Opt && activeVFS.Hold() {
			fs.Debugf(f, "Reusing VFS from active cache")
			cancel()
			return activeVFS
		}
	}
	// Put the VFS into the active cache
	active[configName] = append(active[configName], vfs)

	// Queue for buffering permission metadata writes. This is separate
	// from the file content cache so it works regardless of cache mode.
	if vfs.Opt.Permissions {
		// --vfs-permissions works through the backend metadata framework:
		// the mode/uid/gid keys round-trip on any metadata-capable remote,
		// but only backends which store those keys themselves (e.g. local
		// as xattrs) interpret them. Warn so this isn't a silent no-op.
		ft := f.Features()
		if !ft.ReadMetadata || !ft.WriteMetadata {
			fs.Logf(f, "--vfs-permissions is set but this remote doesn't support metadata so permissions won't be read or written - see --vfs-permissions")
		} else if ft.IsLocal && runtime.GOOS == "windows" {
			fs.Logf(f, "--vfs-permissions is set but the local backend on Windows cannot store mode or uid/gid (only the read-only bit of mode is honoured) - see --vfs-permissions")
		} else if !metadataSupportsPermissions(f) {
			fs.Logf(f, "--vfs-permissions is set but this remote doesn't store mode/uid/gid itself - permissions only appear if they arrived in the metadata (e.g. from a POSIX source)")
		}
		vfs.permWB = writeback.New(vfs.ctx, &vfs.Opt)
		vfs.pendingPerm = make(map[string]fs.Metadata)
		vfs.permHandles = make(map[string]writeback.Handle)
	}

	// Create root directory
	vfs.root = newDir(vfs, f, nil, fsDir)

	// Start polling function
	features := vfs.f.Features()
	if do := features.ChangeNotify; do != nil {
		vfs.pollChan = make(chan time.Duration)
		do(vfs.ctx, vfs.root.changeNotify, vfs.pollChan)
		vfs.pollChan <- time.Duration(vfs.Opt.PollInterval)
	} else if vfs.Opt.PollInterval > 0 {
		fs.Infof(f, "poll-interval is not supported by this remote")
	}

	// Warn if can't stream
	if !vfs.Opt.ReadOnly && vfs.Opt.CacheMode < vfscommon.CacheModeWrites && features.PutStream == nil {
		fs.Logf(f, "--vfs-cache-mode writes or full is recommended for this remote as it can't stream")
	}

	// Warn if we handle symlinks
	if vfs.Opt.Links {
		fs.Logf(f, "Symlinks support enabled")
	}

	// Pin the Fs into the cache so that when we use cache.NewFs
	// with the same remote string we get this one. The Pin is
	// removed when the vfs is finalized
	cache.PinUntilFinalized(f, vfs)

	// Refresh the dircache if required
	if vfs.Opt.Refresh {
		go vfs.refresh()
	}

	// Handle supported signals
	go vfs.signalHandler(ctx)

	// This can take some time so do it after the Pin
	vfs.SetCacheMode(vfs.Opt.CacheMode)

	return vfs
}

// refresh the directory cache for all directories
func (vfs *VFS) refresh() {
	defer vfscommon.RecoverPanic(vfs.f, nil)
	fs.Debugf(vfs.f, "Refreshing VFS directory cache")
	err := vfs.root.readDirTree()
	if err != nil {
		fs.Errorf(vfs.f, "Error refreshing VFS directory cache: %v", err)
	}
}

// Reload VFS cache on SIGHUP
func (vfs *VFS) signalHandler(ctx context.Context) {
	sigHup := make(chan os.Signal, 1)
	NotifyOnSigHup(sigHup)

	waiting := true
	for waiting {
		select {
		case <-ctx.Done():
			waiting = false
		case <-sigHup:
			root, err := vfs.Root()
			if err != nil {
				fs.Errorf(vfs.Fs(), "Error reading root: %v", err)
			} else {
				root.ForgetAll()
			}
		}
	}
}

// Stats returns info about the VFS
func (vfs *VFS) Stats() (out rc.Params) {
	out = make(rc.Params)
	out["fs"] = fs.ConfigString(vfs.f)
	out["opt"] = vfs.Opt
	out["inUse"] = vfs.inUse.Load()

	var (
		dirs  int
		files int
	)
	vfs.root.walk(func(d *Dir) {
		dirs++
		files += len(d.items)
	})
	inf := make(rc.Params)
	out["metadataCache"] = inf
	inf["dirs"] = dirs
	inf["files"] = files

	if vfs.cache != nil {
		out["diskCache"] = vfs.cache.Stats()
	}
	if vfs.permWB != nil {
		uploadsInProgress, uploadsQueued := vfs.permWB.Stats()
		out["permWriteBack"] = rc.Params{
			"uploadsInProgress": uploadsInProgress,
			"uploadsQueued":     uploadsQueued,
		}
	}
	return out
}

// Return the number of active cache entries and a VFS if any are in
// the cache.
func activeCacheEntries() (vfs *VFS, count int) {
	activeMu.Lock()
	for _, vfses := range active {
		count += len(vfses)
		if len(vfses) > 0 {
			vfs = vfses[0]
		}
	}
	activeMu.Unlock()
	return vfs, count
}

// ActiveCount returns the total number of VFS instances in the active cache.
func ActiveCount() int {
	_, count := activeCacheEntries()
	return count
}

// Fs returns the Fs passed into the New call
func (vfs *VFS) Fs() fs.Fs {
	return vfs.f
}

// SetCacheMode change the cache mode
func (vfs *VFS) SetCacheMode(cacheMode vfscommon.CacheMode) {
	vfs.shutdownCache()
	vfs.cache = nil
	if cacheMode > vfscommon.CacheModeOff {
		ctx, cancel := context.WithCancel(vfs.ctx)
		cache, err := vfscache.New(ctx, vfs.f, &vfs.Opt, vfs.AddVirtual)
		if err != nil {
			fs.Errorf(nil, "Failed to create vfs cache - disabling: %v", err)
			vfs.Opt.CacheMode = vfscommon.CacheModeOff
			cancel()
			return
		}
		vfs.Opt.CacheMode = cacheMode
		vfs.cancelCache = cancel
		vfs.cache = cache
	}
}

// shutdown the cache if it was running
func (vfs *VFS) shutdownCache() {
	if vfs.cancelCache != nil {
		vfs.cancelCache()
		vfs.cancelCache = nil
	}
}

// Hold takes another reference to the VFS so it isn't shut down until
// a matching call to Shutdown. It returns false, taking no reference,
// if the VFS has already been shut down.
func (vfs *VFS) Hold() bool {
	for {
		n := vfs.inUse.Load()
		if n <= 0 {
			return false
		}
		if vfs.inUse.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// Shutdown stops any background go-routines and removes the VFS from
// the active ache.
func (vfs *VFS) Shutdown() {
	if vfs.inUse.Add(-1) > 0 {
		return
	}

	// Remove from active cache
	activeMu.Lock()
	configName := fs.ConfigString(vfs.f)
	activeVFSes := active[configName]
	for i, activeVFS := range activeVFSes {
		if activeVFS == vfs {
			activeVFSes[i] = nil
			active[configName] = slices.Delete(activeVFSes, i, i+1)
			break
		}
	}
	activeMu.Unlock()

	vfs.shutdownCache()

	// Write back any buffered permission changes before the background
	// goroutines are cancelled so a graceful shutdown persists them.
	vfs.FlushPermissions()

	// Cancel any background go routines
	vfs.cancel()

	vfs.pollMu.Lock()
	if vfs.pollChan != nil {
		close(vfs.pollChan)
		vfs.pollChan = nil
	}
	vfs.pollMu.Unlock()
}

// CleanUp deletes the contents of the on disk cache
func (vfs *VFS) CleanUp() error {
	if vfs.Opt.CacheMode == vfscommon.CacheModeOff {
		return nil
	}
	return vfs.cache.CleanUp()
}

// FlushDirCache empties the directory cache
func (vfs *VFS) FlushDirCache() {
	vfs.root.ForgetAll()
}

// countInUse returns the number of files open for write and the
// number of cached files which are open or waiting to be uploaded.
func (vfs *VFS) countInUse() (writers, cacheInUse int) {
	writers = vfs.root.countActiveWriters()
	if vfs.cache != nil {
		cacheInUse = vfs.cache.TotalInUse()
	}
	return writers, cacheInUse
}

// Busy returns true if the VFS has files open for write or cached
// files which are open or waiting to be uploaded.
//
// It may block while a directory is being read from the remote.
func (vfs *VFS) Busy() bool {
	writers, cacheInUse := vfs.countInUse()
	return writers != 0 || cacheInUse != 0
}

// WaitForWriters sleeps until all writers have finished or
// time.Duration has elapsed
func (vfs *VFS) WaitForWriters(timeout time.Duration) {
	defer log.Trace(nil, "timeout=%v", timeout)("")
	tickTime := 10 * time.Millisecond
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTimer(tickTime)
	defer tick.Stop()
	tick.Stop()
	for {
		writers, cacheInUse := vfs.countInUse()
		if writers == 0 && cacheInUse == 0 {
			return
		}
		fs.Debugf(nil, "Still %d writers active and %d cache items in use, waiting %v", writers, cacheInUse, tickTime)
		tick.Reset(tickTime)
		select {
		case <-tick.C:
		case <-deadline.C:
			fs.Errorf(nil, "Exiting even though %d writers active and %d cache items in use after %v\n%s", writers, cacheInUse, timeout, vfs.cache.Dump())
			return
		}
		tickTime *= 2
		if tickTime > time.Second {
			tickTime = time.Second
		}
	}
}

// Root returns the root node
func (vfs *VFS) Root() (*Dir, error) {
	// fs.Debugf(vfs.f, "Root()")
	return vfs.root, nil
}

var inodeCount atomic.Uint64

// newInode creates a new unique inode number
func newInode() (inode uint64) {
	return inodeCount.Add(1)
}

// Stat finds the Node by path starting from the root
//
// It is the equivalent of os.Stat - Node contains the os.FileInfo
// interface.
func (vfs *VFS) Stat(path string) (node Node, err error) {
	path = strings.Trim(path, "/")
	node = vfs.root
	for path != "" {
		i := strings.IndexRune(path, '/')
		var name string
		if i < 0 {
			name, path = path, ""
		} else {
			name, path = path[:i], path[i+1:]
		}
		if name == "" {
			continue
		}
		dir, ok := node.(*Dir)
		if !ok {
			// We need to look in a directory, but found a file
			return nil, ENOENT
		}
		node, err = dir.Stat(name)
		if err != nil {
			return nil, err
		}
	}
	return
}

// StatParent finds the parent directory and the leaf name of a path
func (vfs *VFS) StatParent(name string) (dir *Dir, leaf string, err error) {
	name = strings.Trim(name, "/")
	parent, leaf := path.Split(name)
	node, err := vfs.Stat(parent)
	if err != nil {
		return nil, "", err
	}
	if node.IsFile() {
		return nil, "", os.ErrExist
	}
	dir = node.(*Dir)
	return dir, leaf, nil
}

// decodeOpenFlags returns a string representing the open flags
func decodeOpenFlags(flags int) string {
	var out []string
	rdwrMode := flags & accessModeMask
	switch rdwrMode {
	case os.O_RDONLY:
		out = append(out, "O_RDONLY")
	case os.O_WRONLY:
		out = append(out, "O_WRONLY")
	case os.O_RDWR:
		out = append(out, "O_RDWR")
	default:
		out = append(out, fmt.Sprintf("0x%X", rdwrMode))
	}
	if flags&os.O_APPEND != 0 {
		out = append(out, "O_APPEND")
	}
	if flags&os.O_CREATE != 0 {
		out = append(out, "O_CREATE")
	}
	if flags&os.O_EXCL != 0 {
		out = append(out, "O_EXCL")
	}
	if flags&os.O_SYNC != 0 {
		out = append(out, "O_SYNC")
	}
	if flags&os.O_TRUNC != 0 {
		out = append(out, "O_TRUNC")
	}
	flags &^= accessModeMask | os.O_APPEND | os.O_CREATE | os.O_EXCL | os.O_SYNC | os.O_TRUNC
	if flags != 0 {
		out = append(out, fmt.Sprintf("0x%X", flags))
	}
	return strings.Join(out, "|")
}

// OpenFile a file according to the flags and perm provided
func (vfs *VFS) OpenFile(name string, flags int, perm os.FileMode) (fd Handle, err error) {
	defer log.Trace(name, "flags=%s, perm=%v", decodeOpenFlags(flags), perm)("fd=%v, err=%v", &fd, &err)

	// http://pubs.opengroup.org/onlinepubs/7908799/xsh/open.html
	// The result of using O_TRUNC with O_RDONLY is undefined.
	// Linux seems to truncate the file, but we prefer to return EINVAL
	if flags&accessModeMask == os.O_RDONLY && flags&os.O_TRUNC != 0 {
		return nil, EINVAL
	}

	node, err := vfs.Stat(name)
	if err != nil {
		if err != ENOENT || flags&os.O_CREATE == 0 {
			return nil, err
		}
		// If not found and O_CREATE then create the file
		dir, leaf, err := vfs.StatParent(name)
		if err != nil {
			return nil, err
		}
		node, err = dir.Create(leaf, flags)
		if err != nil {
			return nil, err
		}
	}
	return node.Open(flags)
}

// Open opens the named file for reading. If successful, methods on
// the returned file can be used for reading; the associated file
// descriptor has mode O_RDONLY.
func (vfs *VFS) Open(name string) (Handle, error) {
	return vfs.OpenFile(name, os.O_RDONLY, 0)
}

// Create creates the named file with mode 0666 (before umask), truncating
// it if it already exists. If successful, methods on the returned
// File can be used for I/O; the associated file descriptor has mode
// O_RDWR.
func (vfs *VFS) Create(name string) (Handle, error) {
	return vfs.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
}

// Rename oldName to newName
func (vfs *VFS) Rename(oldName, newName string) error {
	// find the parent directories
	oldDir, oldLeaf, err := vfs.StatParent(oldName)
	if err != nil {
		return err
	}
	newDir, newLeaf, err := vfs.StatParent(newName)
	if err != nil {
		return err
	}
	err = oldDir.Rename(oldLeaf, newLeaf, newDir)
	if err != nil {
		return err
	}
	return nil
}

// This works out the missing values from (total, used, free) using
// unknownFree as the intended free space
func fillInMissingSizes(total, used, free, unknownFree int64) (newTotal, newUsed, newFree int64) {
	if total < 0 {
		if free >= 0 {
			total = free
		} else {
			total = unknownFree
		}
		if used >= 0 {
			total += used
		}
	}
	// total is now defined
	if used < 0 {
		if free >= 0 {
			used = total - free
		} else {
			used = 0
		}
	}
	// used is now defined
	if free < 0 {
		free = total - used
		if free < 0 {
			free = 0
		}
	}
	return total, used, free
}

// If the total size isn't known then we will aim for this many bytes free (1 PiB)
const unknownFreeBytes = 1 << 50

// Statfs returns into about the filing system if known
//
// The values will be -1 if they aren't known
//
// This information is cached for the DirCacheTime interval
func (vfs *VFS) Statfs() (total, used, free int64) {
	// defer log.Trace("/", "")("total=%d, used=%d, free=%d", &total, &used, &free)
	vfs.usageMu.Lock()
	defer vfs.usageMu.Unlock()
	total, used, free = -1, -1, -1
	doAbout := vfs.f.Features().About
	if (doAbout != nil || vfs.Opt.UsedIsSize) && (vfs.usageTime.IsZero() || time.Since(vfs.usageTime) >= time.Duration(vfs.Opt.DirCacheTime)) {
		var err error
		ctx := vfs.ctx
		if doAbout == nil {
			vfs.usage = &fs.Usage{}
		} else {
			vfs.usage, err = doAbout(ctx)
		}
		if vfs.Opt.UsedIsSize {
			var usedBySizeAlgorithm int64
			// Algorithm from `rclone size`
			err = walk.ListR(ctx, vfs.f, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
				entries.ForObject(func(o fs.Object) {
					usedBySizeAlgorithm += o.Size()
				})
				return nil
			})
			vfs.usage.Used = &usedBySizeAlgorithm
			// if we read a Total size then we should calculate Free from it
			if vfs.usage.Total != nil {
				vfs.usage.Free = nil
			}
		}
		vfs.usageTime = time.Now()
		if err != nil {
			fs.Errorf(vfs.f, "Statfs failed: %v", err)
			return
		}
	}

	if u := vfs.usage; u != nil {
		if u.Total != nil {
			total = *u.Total
		}
		if u.Free != nil {
			free = *u.Free
		}
		if u.Used != nil {
			used = *u.Used
		}
	}

	if int64(vfs.Opt.DiskSpaceTotalSize) >= 0 {
		total = int64(vfs.Opt.DiskSpaceTotalSize)
	}

	total, used, free = fillInMissingSizes(total, used, free, unknownFreeBytes)
	return
}

// Remove removes the named file or (empty) directory.
func (vfs *VFS) Remove(name string) error {
	node, err := vfs.Stat(name)
	if err != nil {
		return err
	}
	err = node.Remove()
	if err != nil {
		return err
	}
	return nil
}

// Chtimes changes the access and modification times of the named file, similar
// to the Unix utime() or utimes() functions.
//
// The underlying filesystem may truncate or round the values to a less precise
// time unit.
func (vfs *VFS) Chtimes(name string, atime time.Time, mtime time.Time) error {
	node, err := vfs.Stat(name)
	if err != nil {
		return err
	}
	err = node.SetModTime(mtime)
	if err != nil {
		return err
	}
	return nil
}

// Chmod changes the permission bits of the named file or directory.
//
// Changing a file's mode bits is not supported (so this returns ENOSYS),
// as the object metadata has no way to represent them. If name is a
// symlink the permission of the link itself is changed, not its target
// (like lchmod). It does not follow the link, so it works on symlinks
// whose target doesn't exist.
//
// When --vfs-permissions is enabled the permissions are stored in the object
// metadata, so this can change them. The change is applied to the in-memory
// permissions immediately (so it is visible locally at once) and the new value
// is buffered and written back to the object metadata once --vfs-write-back
// elapses, just like a file data write. It returns ENOSYS if the file exists
// but can't have its permissions changed and ENOENT if it doesn't.
func (vfs *VFS) Chmod(name string, mode os.FileMode) error {
	if vfs.Opt.ReadOnly {
		return EROFS
	}
	node, err := vfs.Stat(name)
	if err != nil {
		return err
	}
	if !vfs.Opt.Permissions {
		return ENOSYS
	}
	fileType := os.FileMode(0o100000) // regular file
	if node.IsDir() {
		fileType = os.FileMode(0o040000)
	} else if f, ok := node.(*File); ok && f.isLink {
		fileType = os.FileMode(0o120000)
	}
	mode = os.FileMode(uint32(mode)&0o7777) | fileType
	return vfs.setPermMetadata(node, func(metadata fs.Metadata) {
		metadata[fs.MetadataKeyMode] = fmt.Sprintf("%0o", uint32(mode))
	})
}

// Chown changes the uid and gid of the named file.
//
// If name is a symlink the ownership of the link itself is changed,
// not its target (like lchown). It does not follow the link, so it
// works on symlinks whose target doesn't exist.
//
// When --vfs-permissions is enabled the ownership is stored in the object
// metadata, so this can change it. The change is applied to the in-memory
// ownership immediately and the new value is buffered and written back to the
// object metadata once --vfs-write-back elapses, just like a file data write.
// It returns ENOSYS if the file exists but can't have its ownership changed and
// ENOENT if it doesn't. A uid or gid of -1 leaves that field unchanged.
func (vfs *VFS) Chown(name string, uid, gid int) error {
	if vfs.Opt.ReadOnly {
		return EROFS
	}
	node, err := vfs.Stat(name)
	if err != nil {
		return err
	}
	if !vfs.Opt.Permissions {
		return ENOSYS
	}
	return vfs.setPermMetadata(node, func(metadata fs.Metadata) {
		if uid >= 0 {
			metadata[fs.MetadataKeyUID] = strconv.Itoa(uid)
		}
		if gid >= 0 {
			metadata[fs.MetadataKeyGID] = strconv.Itoa(gid)
		}
	})
}

// setPermMetadata buffers a POSIX permission change for the node's object so
// it is written back to the object metadata once --vfs-write-back elapses.
//
// The update function is called with a fresh metadata map that it fills with
// the permission keys that changed; only those keys are written back, letting
// the backend merge them without clobbering other user metadata.
//
// It applies the change to the in-memory node permissions immediately so it is
// visible locally at once. It returns ENOSYS if the object can't have its
// metadata set in place.
func (vfs *VFS) setPermMetadata(node Node, update func(fs.Metadata)) error {
	pw, ok := node.(permWritable)
	if !ok {
		return ENOSYS
	}
	// If the entry is known and can't have its metadata set in place, fail
	// now rather than silently dropping the change at write back time.
	if entry := node.DirEntry(); entry != nil {
		if _, ok := entry.(fs.SetMetadataer); !ok {
			return ENOSYS
		}
	}
	keys := make(fs.Metadata)
	update(keys)
	pw._setPermKeys(keys)
	return nil
}

// _enqueuePerm adds (or re-arms) a permission writeback for the node in the
// VFS permission writeback queue, returning the handle to store on the node.
func (vfs *VFS) _enqueuePerm(handle writeback.Handle, name string, putFn writeback.PutFn) writeback.Handle {
	if vfs.permWB == nil {
		return handle
	}
	return vfs.permWB.Add(handle, name, 0, true, putFn)
}

// pendingSetPerm records buffered permission keys for the object at the given
// remote path and (re)queues them for writeback. Keying by path means the
// buffered state survives the directory cache being re-read, and repeated
// changes to the same object coalesce into a single write.
func (vfs *VFS) pendingSetPerm(path string, keys fs.Metadata) {
	vfs.permMu.Lock()
	pending := vfs.pendingPerm[path]
	if pending == nil {
		pending = make(fs.Metadata, len(keys))
		vfs.pendingPerm[path] = pending
	}
	for k, v := range keys {
		pending[k] = v
	}
	handle := vfs.permHandles[path]
	vfs.permMu.Unlock()

	handle = vfs._enqueuePerm(handle, path, func(ctx context.Context) error {
		return vfs._flushPerm(ctx, path)
	})
	vfs.permMu.Lock()
	vfs.permHandles[path] = handle
	vfs.permMu.Unlock()
}

// pendingPermFor returns a copy of the pending permission keys for the object
// at the given path, or nil if there are none.
func (vfs *VFS) pendingPermFor(path string) fs.Metadata {
	vfs.permMu.Lock()
	defer vfs.permMu.Unlock()
	p := vfs.pendingPerm[path]
	if p == nil {
		return nil
	}
	return maps.Clone(p)
}

// _flushPerm writes the pending permission keys for the object at the given
// path to its object metadata. It is called by the writeback queue once the
// keys expire, or directly when the object materializes after a write.
//
// The pending keys are merged into the existing object metadata before the
// write so the change works on backends whose SetMetadata replaces the whole
// metadata map rather than merging per-key.
//
// It returns a non-nil error only for transient failures so the writeback
// queue can retry; permanent conditions drop the pending keys.
func (vfs *VFS) _flushPerm(ctx context.Context, path string) error {
	keys := vfs.pendingPermFor(path)
	if len(keys) == 0 {
		return nil
	}
	node, err := vfs.Stat(path)
	if err != nil {
		// The node no longer exists so drop the pending keys.
		vfs.delPendingPerm(path)
		return nil
	}
	entry := node.DirEntry()
	if entry == nil {
		// The object is not materialized yet (the file is still being
		// written); the pending keys stay and will be flushed when the
		// object appears.
		return nil
	}
	setter, ok := entry.(fs.SetMetadataer)
	if !ok {
		vfs.delPendingPerm(path)
		return nil
	}
	// Merge the pending permission keys into the existing object metadata so
	// that a SetMetadata which replaces the whole map doesn't wipe out other
	// user metadata. Backends which merge per-key are unaffected.
	metadata, err := fs.GetMetadata(ctx, entry)
	if err != nil {
		return err
	}
	if metadata == nil {
		metadata = fs.Metadata{}
	} else {
		metadata = maps.Clone(metadata)
	}
	metadata.Merge(keys)
	err = setter.SetMetadata(ctx, metadata)
	if err != nil {
		if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorNotImplemented) {
			// The object is gone or can't be changed so drop the keys.
			vfs.delPendingPerm(path)
			return nil
		}
		return err
	}
	vfs.delPendingPerm(path)
	return nil
}

// delPendingPerm removes the pending permission state for the given path.
func (vfs *VFS) delPendingPerm(path string) {
	vfs.permMu.Lock()
	delete(vfs.pendingPerm, path)
	delete(vfs.permHandles, path)
	vfs.permMu.Unlock()
}

// flushPerms immediately writes any pending permission keys for the path to
// the object metadata. It is used once a file's object materializes after a
// write so that a permission change made while it was being written is
// persisted at upload time.
func (vfs *VFS) flushPerms(path string) {
	if vfs.permWB == nil || !vfs.Opt.Permissions {
		return
	}
	// If the write fails transitorily, re-queue for the writeback to retry.
	if err := vfs._flushPerm(vfs.ctx, path); err != nil {
		vfs.permMu.Lock()
		handle := vfs.permHandles[path]
		h := vfs._enqueuePerm(handle, path, func(ctx context.Context) error {
			return vfs._flushPerm(ctx, path)
		})
		vfs.permHandles[path] = h
		vfs.permMu.Unlock()
	}
}

// FlushPermissions forces any buffered permission metadata changes to be
// written back to the remote immediately, waiting for them to complete, and
// returns the number flushed.
func (vfs *VFS) FlushPermissions() int {
	if vfs.permWB == nil {
		return 0
	}
	return vfs.permWB.Flush()
}

// metadataSupportsPermissions reports whether the backend advertises that it
// stores the mode, uid and gid keys itself, by checking its registered
// metadata help. Backends which don't declare the keys (most cloud remotes)
// still round-trip the keys if they arrived via the metadata framework, but
// don't interpret them.
func metadataSupportsPermissions(f fs.Fs) bool {
	ri := fs.FindFromFs(f)
	if ri == nil || ri.MetadataInfo == nil {
		// Can't tell, so assume the keys may be present.
		return true
	}
	for _, key := range []string{fs.MetadataKeyMode, fs.MetadataKeyUID, fs.MetadataKeyGID} {
		if _, ok := ri.MetadataInfo.System[key]; !ok {
			return false
		}
	}
	return true
}

// mkdir creates a new directory with the specified name and permission bits
// (before umask) returning the new directory node.
func (vfs *VFS) mkdir(name string, perm os.FileMode) (*Dir, error) {
	// The root directory node always exists, but the directory it
	// represents may not, so make that on the backend.
	if strings.Trim(name, "/") == "" {
		if vfs.Opt.ReadOnly {
			return nil, EROFS
		}
		err := vfs.f.Mkdir(vfs.ctx, "")
		if err != nil {
			fs.Errorf(vfs.root, "Dir.Mkdir failed to create directory: %v", err)
			return nil, err
		}
		return vfs.root, nil
	}
	dir, leaf, err := vfs.StatParent(name)
	if err != nil {
		return nil, err
	}
	return dir.Mkdir(leaf)
}

// Mkdir creates a new directory with the specified name and permission bits
// (before umask).
func (vfs *VFS) Mkdir(name string, perm os.FileMode) error {
	_, err := vfs.mkdir(name, perm)
	return err
}

// mkdirAll creates a new directory with the specified name and
// permission bits (before umask) and all of its parent directories up
// to the root.
func (vfs *VFS) mkdirAll(name string, perm os.FileMode) (dir *Dir, err error) {
	name = strings.Trim(name, "/")
	// the root directory node already exists even if the directory isn't created yet
	if name == "" {
		return vfs.root, nil
	}
	var parent, leaf string
	dir, leaf, err = vfs.StatParent(name)
	if err == ENOENT {
		parent, leaf = path.Split(name)
		dir, err = vfs.mkdirAll(parent, perm)
	}
	if err != nil {
		return nil, err
	}
	dir, err = dir.Mkdir(leaf)
	if err != nil {
		return nil, err
	}
	return dir, nil
}

// MkdirAll creates a new directory with the specified name and
// permission bits (before umask) and all of its parent directories up
// to the root.
func (vfs *VFS) MkdirAll(name string, perm os.FileMode) error {
	_, err := vfs.mkdirAll(name, perm)
	return err
}

// ReadDir reads the directory named by dirname and returns
// a list of directory entries sorted by filename.
func (vfs *VFS) ReadDir(dirname string) ([]os.FileInfo, error) {
	f, err := vfs.Open(dirname)
	if err != nil {
		return nil, err
	}
	list, err := f.Readdir(-1)
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name() < list[j].Name() })
	return list, nil
}

// ReadFile reads the file named by filename and returns the contents.
// A successful call returns err == nil, not err == EOF. Because ReadFile
// reads the whole file, it does not treat an EOF from Read as an error
// to be reported.
func (vfs *VFS) ReadFile(filename string) (b []byte, err error) {
	f, err := vfs.Open(filename)
	if err != nil {
		return nil, err
	}
	defer fs.CheckClose(f, &err)
	return io.ReadAll(f)
}

// WriteFile writes data to the named file, creating it if necessary. If the
// file does not exist, WriteFile creates it with permissions perm (before
// umask); otherwise WriteFile truncates it before writing, without changing
// permissions. Since WriteFile requires multiple system calls to complete,
// a failure mid-operation can leave the file in a partially written state.
func (vfs *VFS) WriteFile(name string, data []byte, perm os.FileMode) (err error) {
	fh, err := vfs.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer fs.CheckClose(fh, &err)
	_, err = fh.Write(data)
	return err
}

// AddVirtual adds the object (file or dir) to the directory cache
//
// This is used by the vfs cache to insert objects that are uploading
// into the directory tree.
func (vfs *VFS) AddVirtual(remote string, size int64, isDir bool) (err error) {
	remote = strings.TrimRight(remote, "/")
	var dir *Dir
	var parent, leaf string
	if vfs.f.Features().CanHaveEmptyDirectories {
		dir, leaf, err = vfs.StatParent(remote)
	} else {
		// Create parent of virtual directory since backend can't have empty directories
		parent, leaf = path.Split(remote)
		dir, err = vfs.mkdirAll(parent, os.FileMode(vfs.Opt.DirPerms))
	}
	if err != nil {
		return err
	}
	dir.AddVirtual(leaf, size, isDir)
	return nil
}

// Readlink returns the destination of the named symbolic link.
// If there is an error, it will be of type *PathError.
func (vfs *VFS) Readlink(name string) (s string, err error) {
	if !vfs.Opt.Links {
		fs.Errorf(nil, "symlinks not supported without the --links flag: %v", name)
		return "", ENOSYS
	}
	node, err := vfs.Stat(name)
	if err != nil {
		return "", err
	}
	file, ok := node.(*File)
	if !ok || !file.IsSymlink() {
		return "", EINVAL // not a symlink
	}
	fd, err := file.Open(os.O_RDONLY | o_SYMLINK)
	if err != nil {
		return "", err
	}
	defer fs.CheckClose(fd, &err)
	b, err := io.ReadAll(fd)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// CreateSymlink creates newname as a symbolic link to oldname.
// On Windows, a symlink to a non-existent oldname creates a file symlink;
// if oldname is later created as a directory the symlink will not work.
// It returns the node created
func (vfs *VFS) CreateSymlink(oldname, newname string) (node Node, err error) {
	if !vfs.Opt.Links {
		fs.Errorf(newname, "symlinks not supported without the --links flag")
		return nil, ENOSYS
	}

	// Destination can't exist
	_, err = vfs.Stat(newname)
	if err == nil {
		return nil, EEXIST
	} else if err != ENOENT {
		return nil, err
	}

	// Find the parent
	dir, leaf, err := vfs.StatParent(newname)
	if err != nil {
		return nil, err
	}

	// Create the file node
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC | o_SYMLINK
	file, err := dir.Create(leaf, flags)
	if err != nil {
		return nil, err
	}

	// Force the file to be a link
	file.setSymlink()

	// Open the file
	fh, err := file.Open(flags)
	if err != nil {
		return nil, err
	}
	defer fs.CheckClose(fh, &err)

	// Write the symlink data
	_, err = fh.Write([]byte(strings.ReplaceAll(oldname, "\\", "/")))
	if err != nil {
		return nil, err
	}

	return file, nil
}

// Symlink creates newname as a symbolic link to oldname.
// On Windows, a symlink to a non-existent oldname creates a file symlink;
// if oldname is later created as a directory the symlink will not work.
func (vfs *VFS) Symlink(oldname, newname string) error {
	_, err := vfs.CreateSymlink(oldname, newname)
	return err
}

// Return true if name represents a metadata file
//
// It returns the underlying path
func (vfs *VFS) isMetadataFile(name string) (rawName string, found bool) {
	ext := vfs.Opt.MetadataExtension
	if ext == "" {
		return name, false
	}
	rawName, found = strings.CutSuffix(name, ext)
	return rawName, found
}
