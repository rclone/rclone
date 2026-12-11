//go:build unix

package nfs

import (
	"os"
	"path"
	"strings"
	"sync"
	"time"

	billy "github.com/go-git/go-billy/v5"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/willscott/go-nfs/file"
)

// setSys sets the Sys() call up for the vfs.Node passed in
//
// The billy abstraction layer does not extend to exposing `uid` and `gid`
// ownership of files. If ownership is important to your file system, you
// will need to ensure that the `os.FileInfo` meets additional constraints.
// In particular, the `Sys()` escape hatch is queried by this library, and
// if your file system populates a [`syscall.Stat_t`](https://golang.org/pkg/syscall/#Stat_t)
// concrete struct, the ownership specified in that object will be used.
// It can also return a file.FileInfo which is easier to manage cross platform
func setSys(fi os.FileInfo) {
	node, ok := fi.(vfs.Node)
	if !ok {
		fs.Errorf(fi, "internal error: %T is not a vfs.Node", fi)
		return
	}
	vfs := node.VFS()
	// Set the UID and GID for the node passed in from the VFS defaults.
	stat := file.FileInfo{
		Nlink:  1,
		UID:    vfs.Opt.UID,
		GID:    vfs.Opt.GID,
		Fileid: node.Inode(), // without this mounting doesn't work on Linux
	}
	node.SetSys(&stat)
}

// FS is our wrapper around the VFS to properly support billy.Filesystem interface
type FS struct {
	vfs  *vfs.VFS
	root string // absolute path within the VFS this FS is rooted at; empty means VFS root
}

// fullPath returns the absolute path within the VFS for name, which is
// expressed relative to this FS's root.
func (f *FS) fullPath(name string) string {
	if f.root == "" {
		return name
	}
	return path.Join(f.root, name)
}

// subFS returns a new *FS rooted at root within the VFS. root must already
// be a cleaned absolute path that the caller has validated as a directory.
func (f *FS) subFS(root string) *FS {
	return &FS{vfs: f.vfs, root: root}
}

// ReadDir implements read dir
func (f *FS) ReadDir(p string) (dir []os.FileInfo, err error) {
	p = f.fullPath(p)
	defer log.Trace(p, "")("items=%d, err=%v", &dir, &err)
	dir, err = f.vfs.ReadDir(p)
	if err != nil {
		return nil, err
	}
	for _, fi := range dir {
		setSys(fi)
	}
	return dir, nil
}

type writeLockKey struct {
	vfs  *vfs.VFS
	path string
}

type pathLock struct {
	mu   sync.Mutex
	refs int
}

// writeLocks serializes write opens to the same VFS path so concurrent
// NFS WRITE RPCs (OpenFile, Seek, Write, Close) do not race on a file.
var writeLocks = struct {
	mu sync.Mutex
	m  map[writeLockKey]*pathLock
}{m: map[writeLockKey]*pathLock{}}

func (f *FS) lockPath(p string) func() {
	key := writeLockKey{
		vfs:  f.vfs,
		path: strings.TrimPrefix(path.Clean("/"+p), "/"),
	}
	writeLocks.mu.Lock()
	l := writeLocks.m[key]
	if l == nil {
		l = &pathLock{}
		writeLocks.m[key] = l
	}
	l.refs++
	writeLocks.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		writeLocks.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(writeLocks.m, key)
		}
		writeLocks.mu.Unlock()
	}
}

type lockedFile struct {
	billy.File
	once   sync.Once
	unlock func()
}

func (l *lockedFile) Close() error {
	err := l.File.Close()
	l.once.Do(l.unlock)
	return err
}

func isWrite(flag int) bool {
	return flag&(os.O_WRONLY|os.O_RDWR|os.O_TRUNC|os.O_CREATE|os.O_APPEND) != 0
}

// Create implements creating new files
func (f *FS) Create(filename string) (node billy.File, err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "")("%v, err=%v", &node, &err)
	unlock := f.lockPath(filename)
	node, err = f.vfs.Create(filename)
	if err != nil {
		unlock()
		return nil, err
	}
	return &lockedFile{File: node, unlock: unlock}, nil
}

// Open opens a file
func (f *FS) Open(filename string) (node billy.File, err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "")("%v, err=%v", &node, &err)
	return f.vfs.Open(filename)
}

// OpenFile opens a file
func (f *FS) OpenFile(filename string, flag int, perm os.FileMode) (node billy.File, err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "flag=0x%X, perm=%v", flag, perm)("%v, err=%v", &node, &err)
	if !isWrite(flag) {
		return f.vfs.OpenFile(filename, flag, perm)
	}
	unlock := f.lockPath(filename)
	node, err = f.vfs.OpenFile(filename, flag, perm)
	if err != nil {
		unlock()
		return nil, err
	}
	return &lockedFile{File: node, unlock: unlock}, nil
}

// Stat gets the file stat
func (f *FS) Stat(filename string) (fi os.FileInfo, err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "")("fi=%v, err=%v", &fi, &err)
	fi, err = f.vfs.Stat(filename)
	if err != nil {
		return nil, err
	}
	setSys(fi)
	return fi, nil
}

// Rename renames a file
func (f *FS) Rename(oldpath, newpath string) (err error) {
	oldpath = f.fullPath(oldpath)
	newpath = f.fullPath(newpath)
	defer log.Trace(oldpath, "newpath=%q", newpath)("err=%v", &err)
	return f.vfs.Rename(oldpath, newpath)
}

// Remove deletes a file
func (f *FS) Remove(filename string) (err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "")("err=%v", &err)
	return f.vfs.Remove(filename)
}

// Join joins path elements
func (f *FS) Join(elem ...string) string {
	return path.Join(elem...)
}

// TempFile is not implemented
func (f *FS) TempFile(dir, prefix string) (node billy.File, err error) {
	defer log.Trace(dir, "prefix=%q", prefix)("node=%v, err=%v", &node, &err)
	return nil, os.ErrInvalid
}

// MkdirAll creates a directory and all the ones above it
// it does not redirect to VFS.MkDirAll because that one doesn't
// honor the permissions
func (f *FS) MkdirAll(filename string, perm os.FileMode) (err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "perm=%v", perm)("err=%v", &err)
	parts := strings.Split(filename, "/")
	for i := range parts {
		current := strings.Join(parts[:i+1], "/")
		_, err := f.vfs.Stat(current)
		if err == vfs.ENOENT {
			err = f.vfs.Mkdir(current, perm)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Lstat gets the stats for symlink
func (f *FS) Lstat(filename string) (fi os.FileInfo, err error) {
	filename = f.fullPath(filename)
	defer log.Trace(filename, "")("fi=%v, err=%v", &fi, &err)
	fi, err = f.vfs.Stat(filename)
	if err != nil {
		return nil, err
	}
	setSys(fi)
	return fi, nil
}

// Symlink creates a link pointing to target
func (f *FS) Symlink(target, link string) (err error) {
	link = f.fullPath(link)
	defer log.Trace(target, "link=%q", link)("err=%v", &err)
	return f.vfs.Symlink(target, link)
}

// Readlink reads the contents of link
func (f *FS) Readlink(link string) (result string, err error) {
	link = f.fullPath(link)
	defer log.Trace(link, "")("result=%q, err=%v", &result, &err)
	return f.vfs.Readlink(link)
}

// Chmod changes the file modes
func (f *FS) Chmod(name string, mode os.FileMode) (err error) {
	name = f.fullPath(name)
	defer log.Trace(name, "mode=%v", mode)("err=%v", &err)
	err = f.vfs.Chmod(name, mode)
	// Mask Chmod not implemented
	if err == vfs.ENOSYS {
		err = nil
	}
	return err
}

// Lchown changes the owner of symlink
func (f *FS) Lchown(name string, uid, gid int) (err error) {
	defer log.Trace(name, "uid=%d, gid=%d", uid, gid)("err=%v", &err)
	return f.Chown(name, uid, gid)
}

// Chown changes owner of the file
func (f *FS) Chown(name string, uid, gid int) (err error) {
	name = f.fullPath(name)
	defer log.Trace(name, "uid=%d, gid=%d", uid, gid)("err=%v", &err)
	err = f.vfs.Chown(name, uid, gid)
	// Mask Chown not implemented
	if err == vfs.ENOSYS {
		err = nil
	}
	return err
}

// Chtimes changes the access time and modified time
func (f *FS) Chtimes(name string, atime time.Time, mtime time.Time) (err error) {
	name = f.fullPath(name)
	defer log.Trace(name, "atime=%v, mtime=%v", atime, mtime)("err=%v", &err)
	return f.vfs.Chtimes(name, atime, mtime)
}

// Chroot is not supported in VFS
func (f *FS) Chroot(path string) (FS billy.Filesystem, err error) {
	defer log.Trace(path, "")("FS=%v, err=%v", &FS, &err)
	return nil, os.ErrInvalid
}

// Root returns the root of a VFS
func (f *FS) Root() (root string) {
	defer log.Trace(nil, "")("root=%q", &root)
	if f.root == "" {
		return f.vfs.Fs().Root()
	}
	return path.Join(f.vfs.Fs().Root(), f.root)
}

// Capabilities exports the filesystem capabilities
func (f *FS) Capabilities() (caps billy.Capability) {
	defer log.Trace(nil, "")("caps=%v", &caps)
	if f.vfs.Opt.CacheMode == vfscommon.CacheModeOff {
		return billy.ReadCapability | billy.SeekCapability
	}
	return billy.WriteCapability | billy.ReadCapability |
		billy.ReadAndWriteCapability | billy.SeekCapability | billy.TruncateCapability
}

// Interface check
var (
	_ billy.Filesystem = (*FS)(nil)
	_ billy.Change     = (*FS)(nil)
)
