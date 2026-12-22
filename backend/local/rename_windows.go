//go:build windows

package local

import (
	"os"
	"path/filepath"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"golang.org/x/sys/windows"
)

// renameInRoot renames srcPath to dstRel within root.
//
// The parent of dstRel is opened through root and the rename made relative
// to that handle, so it lands inside root whatever happens to the path
// afterwards. srcPath may lie outside root.
func (f *Fs) renameInRoot(root *os.Root, srcPath, dstRel string) (err error) {
	dir, err := root.Open(filepath.Dir(dstRel))
	if err != nil {
		return err
	}
	defer fs.CheckClose(dir, &err)
	if err = renameat(srcPath, windows.Handle(dir.Fd()), filepath.Base(dstRel)); err != nil {
		return &os.LinkError{Op: "renameat", Old: srcPath, New: filepath.Join(f.root, dstRel), Err: err}
	}
	return nil
}

// fileRenameInformation is FILE_RENAME_INFORMATION with FileName extending
// past the end of the struct.
type fileRenameInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [1]uint16
}

// renameat renames oldPath to newName in the directory newDir, replacing
// any file there in the same way as os.Rename.
func renameat(oldPath string, newDir windows.Handle, newName string) error {
	oldPathPtr, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return err
	}
	// Open the reparse point rather than its target so a symlink is
	// renamed itself, as os.Rename does.
	h, err := windows.CreateFile(oldPathPtr,
		windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer func() {
		_ = windows.CloseHandle(h)
	}()

	newName16, err := windows.UTF16FromString(newName)
	if err != nil {
		return err
	}
	newName16 = newName16[:len(newName16)-1] // FileName isn't NUL terminated
	var info fileRenameInformation
	nameOffset := unsafe.Offsetof(info.FileName)
	// NtSetInformationFile rejects a buffer shorter than the struct, which a
	// one character name would otherwise give.
	buf := make([]byte, max(unsafe.Sizeof(info), nameOffset+uintptr(len(newName16))*2))
	infoPtr := (*fileRenameInformation)(unsafe.Pointer(&buf[0]))
	infoPtr.ReplaceIfExists = 1
	infoPtr.RootDirectory = newDir
	infoPtr.FileNameLength = uint32(len(newName16) * 2)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&buf[nameOffset])), len(newName16)), newName16)

	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtSetInformationFile(h, &iosb, &buf[0], uint32(len(buf)), windows.FileRenameInformation)
	if status, ok := err.(windows.NTStatus); ok {
		// Return the Win32 error os.Rename would so os.IsNotExist etc work.
		return status.Errno()
	}
	return err
}
