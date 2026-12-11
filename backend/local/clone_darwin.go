//go:build darwin && cgo

// Package local provides a filesystem interface
package local

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/go-darwin/apfs"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/random"
	"golang.org/x/sys/unix"
)

// Copy src to this remote using server-side copy operations.
//
// # This is stored with the remote path given
//
// # It returns the destination Object and a possible error
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantCopy
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	if runtime.GOOS != "darwin" || f.opt.NoClone {
		return nil, fs.ErrorCantCopy
	}
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't clone - not same remote type")
		return nil, fs.ErrorCantCopy
	}
	if f.opt.TranslateSymlinks && srcObj.translatedLink { // in --links mode, use cloning only for regular files
		return nil, fs.ErrorCantCopy
	}

	// Fetch metadata if --metadata is in use
	meta, err := fs.GetMetadataOptions(ctx, f, src, fs.MetadataAsOpenOptions(ctx))
	if err != nil {
		return nil, fmt.Errorf("copy: failed to read metadata: %w", err)
	}

	// Create destination
	dstObj, err := f.newObject(remote)
	if err != nil {
		return nil, err
	}
	err = dstObj.mkdirAll()
	if err != nil {
		return nil, err
	}

	srcPath := srcObj.path
	if f.opt.FollowSymlinks { // in --copy-links mode, find the real file being pointed to and pass that in instead
		srcPath, err = filepath.EvalSymlinks(srcPath)
		if err != nil {
			return nil, err
		}
	}

	dstPath, err := f.localPath(remote)
	if err != nil {
		return nil, err
	}
	if f.opt.TranslateSymlinks {
		err = f.cloneInRoot(srcPath, dstPath)
		if err != nil {
			// clonefile can't clone across volumes or on filesystems
			// without clone support, so fall back to a normal copy.
			fs.Debugf(src, "Can't clone: %v: trying copy", err)
			return nil, fs.ErrorCantCopy
		}
	} else {
		err = cloneOver(srcPath, dstPath)
	}
	if err != nil {
		return nil, err
	}

	// Set metadata if --metadata is in use
	if meta != nil {
		err = dstObj.writeMetadata(meta)
		if err != nil {
			return nil, fmt.Errorf("copy: failed to set metadata: %w", err)
		}
	}

	return f.NewObject(ctx, remote)
}

// cloneOver clones src to dst, replacing dst if it already exists.
//
// COPYFILE_CLONE implies COPYFILE_EXCL so Clone fails if dst exists.
// Cloning to a temporary name in the same directory and renaming it
// over dst avoids this and leaves dst untouched if the clone fails.
func cloneOver(src, dst string) error {
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return Clone(src, dst)
	}
	tmp := filepath.Join(filepath.Dir(dst), "."+random.String(16)+".rclone-clone")
	err := Clone(src, tmp)
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to clone %q to %q: %w", src, dst, err)
	}
	return nil
}

// cloneInRoot clones src to dst, replacing dst if it already exists.
//
// The parent of dst is opened through os.Root and the clone and rename are
// made relative to it, so a parent directory swapped for a symlink after it
// was checked can't redirect the write out of the destination.
//
// Unlike Clone this doesn't fall back to copying if the clone fails.
func (f *Fs) cloneInRoot(src, dst string) (err error) {
	root, dstRel, err := f.osRoot(dst)
	if err != nil {
		return err
	}
	defer fs.CheckClose(root, &err)
	dir, err := root.Open(filepath.Dir(dstRel))
	if err != nil {
		return err
	}
	defer fs.CheckClose(dir, &err)
	dirfd := int(dir.Fd())
	// clonefile fails if the target exists, so clone to a temporary name
	// and rename it over dst.
	tmp := "." + random.String(16) + ".rclone-clone"
	if err = unix.Clonefileat(unix.AT_FDCWD, src, dirfd, tmp, unix.CLONE_NOFOLLOW); err != nil {
		return &os.LinkError{Op: "clonefileat", Old: src, New: dst, Err: err}
	}
	if err = unix.Renameat(dirfd, tmp, dirfd, filepath.Base(dstRel)); err != nil {
		_ = unix.Unlinkat(dirfd, tmp, 0)
		return &os.LinkError{Op: "renameat", Old: src, New: dst, Err: err}
	}
	return nil
}

// Clone uses APFS cloning if possible, otherwise falls back to copying (with full metadata preservation)
// note that this is closely related to unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) but not 100% identical
// https://opensource.apple.com/source/copyfile/copyfile-173.40.2/copyfile.c.auto.html
func Clone(src, dst string) error {
	state := apfs.CopyFileStateAlloc()
	defer func() {
		if err := apfs.CopyFileStateFree(state); err != nil {
			fs.Errorf(dst, "free state error: %v", err)
		}
	}()
	cloned, err := apfs.CopyFile(src, dst, state, apfs.COPYFILE_CLONE)
	fs.Debugf(dst, "isCloned: %v, error: %v", cloned, err)
	return err
}

// Check the interfaces are satisfied
var (
	_ fs.Copier = &Fs{}
)
