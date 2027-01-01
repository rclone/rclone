//go:build !plan9

package create

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zip"
	"github.com/mholt/archives"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/readers"
)

type zipArchive struct {
	archives.Zip
}

// Archive writes ZIP entries with CRCs and sizes in their local headers.
func (z zipArchive) Archive(ctx context.Context, output io.Writer, files []archives.FileInfo) (err error) {
	zw := zip.NewWriter(output)
	defer fs.CheckClose(zw, &err)
	for _, file := range files {
		if err := z.archiveFile(ctx, zw, file); err != nil {
			return fmt.Errorf("archiving %q: %w", file.NameInArchive, err)
		}
	}
	return nil
}

func (z zipArchive) archiveFile(ctx context.Context, zw *zip.Writer, file archives.FileInfo) (err error) {
	// Buffer one compressed entry on disk so its CRC and sizes are known
	// before writing the local header, even when output is a pipe.
	tmp, err := os.CreateTemp("", "rclone-zip-*")
	if err != nil {
		return err
	}
	defer func() {
		fs.CheckClose(tmp, &err)
		if removeErr := os.Remove(tmp.Name()); removeErr != nil {
			fs.Errorf(tmp.Name(), "Failed to remove temporary ZIP file: %v", removeErr)
		}
	}()
	if err := z.Zip.Archive(ctx, tmp, []archives.FileInfo{file}); err != nil {
		return err
	}
	size, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(tmp, size)
	if err != nil {
		return err
	}
	if len(zr.File) != 1 {
		return fmt.Errorf("expected one ZIP entry, got %d", len(zr.File))
	}
	entry := zr.File[0]
	return copyZipFile(ctx, zw, entry)
}

func copyZipFile(ctx context.Context, zw *zip.Writer, file *zip.File) error {
	raw, err := file.OpenRaw()
	if err != nil {
		return err
	}
	header := file.FileHeader
	header.Flags &^= 8
	centralExtra := header.Extra
	if header.CompressedSize64 >= 1<<32-1 || header.UncompressedSize64 >= 1<<32-1 {
		// Central-directory ZIP64 fields include an offset into the source
		// archive. The destination writer must generate its own offset.
		var extra []byte
		for fields := header.Extra; len(fields) >= 4; {
			size := 4 + int(binary.LittleEndian.Uint16(fields[2:4]))
			if size > len(fields) {
				return zip.ErrFormat
			}
			if binary.LittleEndian.Uint16(fields[:2]) != 1 {
				extra = append(extra, fields[:size]...)
			}
			fields = fields[size:]
		}
		header.ReaderVersion = 45
		var sizes [20]byte
		binary.LittleEndian.PutUint16(sizes[:2], 1)
		binary.LittleEndian.PutUint16(sizes[2:4], 16)
		binary.LittleEndian.PutUint64(sizes[4:12], header.UncompressedSize64)
		binary.LittleEndian.PutUint64(sizes[12:20], header.CompressedSize64)
		header.Extra = append(extra, sizes[:]...)
		centralExtra = extra
	}
	w, err := zw.CreateRaw(&header)
	if err != nil {
		return err
	}
	// CreateRaw writes the local header immediately and retains header for
	// the central directory, where the writer supplies the final offset.
	header.Extra = centralExtra
	_, err = io.Copy(w, readers.NewContextReader(ctx, raw))
	return err
}
