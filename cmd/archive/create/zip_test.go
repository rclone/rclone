//go:build !plan9

package create

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	stdfs "io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/klauspost/compress/zip"
	"github.com/mholt/archives"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopyZipFileZip64(t *testing.T) {
	for _, size := range []uint64{1<<32 - 1, 1 << 32} {
		t.Run(strconv.FormatUint(size, 10), func(t *testing.T) {
			var source bytes.Buffer
			zw := zip.NewWriter(&source)
			w, err := zw.Create("large.bin")
			require.NoError(t, err)
			_, err = w.Write([]byte("PK\x07\x08"))
			require.NoError(t, err)
			require.NoError(t, zw.Close())
			zr, err := zip.NewReader(bytes.NewReader(source.Bytes()), int64(source.Len()))
			require.NoError(t, err)
			entry := zr.File[0]
			entry.UncompressedSize64 = size
			entry.UncompressedSize = 1<<32 - 1
			var extra [28]byte
			binary.LittleEndian.PutUint16(extra[:2], 1)
			binary.LittleEndian.PutUint16(extra[2:4], 24)
			binary.LittleEndian.PutUint64(extra[4:12], size)
			binary.LittleEndian.PutUint64(extra[12:20], entry.CompressedSize64)
			entry.Extra = extra[:]

			var output bytes.Buffer
			zw = zip.NewWriter(&output)
			_, err = zw.Create("first/")
			require.NoError(t, err)
			require.NoError(t, copyZipFile(context.Background(), zw, entry))
			require.NoError(t, zw.Close())
			data := output.Bytes()
			zr, err = zip.NewReader(bytes.NewReader(data), int64(len(data)))
			require.NoError(t, err)
			require.Len(t, zr.File, 2)
			got := zr.File[1]
			assert.Equal(t, size, got.UncompressedSize64)
			assert.Equal(t, entry.CompressedSize64, got.CompressedSize64)
			start, err := got.DataOffset()
			require.NoError(t, err)
			offset := int64(30 + len("first/"))
			header := data[offset : offset+30]
			assert.Equal(t, uint16(45), binary.LittleEndian.Uint16(header[4:6]))
			assert.Zero(t, binary.LittleEndian.Uint16(header[6:8])&8)
			assert.Equal(t, uint16(zip.Deflate), binary.LittleEndian.Uint16(header[8:10]))
			assert.Equal(t, entry.CRC32, binary.LittleEndian.Uint32(header[14:18]))
			assert.Equal(t, uint32(1<<32-1), binary.LittleEndian.Uint32(header[22:26]))
			localExtra := data[offset+30+int64(len(entry.Name)) : start]
			require.Len(t, localExtra, 20)
			assert.Equal(t, uint16(1), binary.LittleEndian.Uint16(localExtra[:2]))
			assert.Equal(t, uint16(16), binary.LittleEndian.Uint16(localExtra[2:4]))
			assert.Equal(t, size, binary.LittleEndian.Uint64(localExtra[4:12]))
			assert.Equal(t, entry.CompressedSize64, binary.LittleEndian.Uint64(localExtra[12:20]))
			require.Len(t, got.Extra, 28)
			assert.Equal(t, uint64(offset), binary.LittleEndian.Uint64(got.Extra[20:28]))
			end := start + int64(got.CompressedSize64)
			assert.Equal(t, []byte("PK\x01\x02"), data[end:end+4])
		})
	}
}

func TestZipArchiveCleanup(t *testing.T) {
	source := filepath.Join(t.TempDir(), "data.txt")
	const content = "hello PK\x07\x08 world"
	require.NoError(t, os.WriteFile(source, []byte(content), 0600))
	info, err := os.Stat(source)
	require.NoError(t, err)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	file := archives.FileInfo{
		FileInfo:      info,
		NameInArchive: "data.txt",
		Open: func() (stdfs.File, error) {
			return os.Open(source)
		},
	}
	var buf bytes.Buffer
	require.NoError(t, archiveFormats["zip"].Archive(context.Background(), &buf, []archives.FileInfo{file}))
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	require.Len(t, zr.File, 1)
	entry := zr.File[0]
	assert.Equal(t, uint16(zip.Deflate), entry.Method)
	assert.Zero(t, entry.Flags&8)
	assert.Equal(t, uint64(len(content)), entry.UncompressedSize64)
	rc, err := entry.Open()
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, content, string(got))
	leftovers, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	assert.Empty(t, leftovers)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, archiveFormats["zip"].Archive(ctx, io.Discard, []archives.FileInfo{file}), context.Canceled)
	leftovers, err = os.ReadDir(tmpDir)
	require.NoError(t, err)
	assert.Empty(t, leftovers)
}
