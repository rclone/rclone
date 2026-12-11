package archive_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mholt/archives"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rclone/rclone/cmd/archive/create"
	"github.com/rclone/rclone/cmd/archive/extract"
	"github.com/rclone/rclone/cmd/archive/list"
)

var (
	t1 = fstest.Time("2017-02-03T04:05:06.499999999Z")
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

func TestCheckValidDestination(t *testing.T) {
	var err error

	ctx := context.Background()
	r := fstest.NewRun(t)

	// create file
	r.WriteObject(ctx, "file1.txt", "111", t1)

	// test checkValidDestination when file exists
	err = create.CheckValidDestination(ctx, r.Fremote, "file1.txt")
	require.NoError(t, err)

	// test checkValidDestination when file does not exist
	err = create.CheckValidDestination(ctx, r.Fremote, "file2.txt")
	require.NoError(t, err)

	// test checkValidDestination when dest is a directory
	if r.Fremote.Features().CanHaveEmptyDirectories {
		err = create.CheckValidDestination(ctx, r.Fremote, "")
		require.ErrorIs(t, err, fs.ErrorIsDir)
	}

	// test checkValidDestination when dest does not exists
	err = create.CheckValidDestination(ctx, r.Fremote, "dir/file.txt")
	require.NoError(t, err)
}

// test archiving to the remote
func testArchiveRemote(t *testing.T, fromLocal bool, subDir string, extension string) {
	var err error
	ctx := context.Background()
	r := fstest.NewRun(t)
	var src, dst fs.Fs
	var f1, f2, f3 fstest.Item

	// create files to archive on src
	if fromLocal {
		// create files to archive on local
		src = r.Flocal
		dst = r.Fremote
		f1 = r.WriteFile("file1.txt", "content 1", t1)
		f2 = r.WriteFile("dir1/sub1.txt", "sub content 1", t1)
		f3 = r.WriteFile("dir2/sub2a.txt", "sub content 2a", t1)
	} else {
		// create files to archive on remote
		src = r.Fremote
		dst = r.Flocal
		f1 = r.WriteObject(ctx, "file1.txt", "content 1", t1)
		f2 = r.WriteObject(ctx, "dir1/sub1.txt", "sub content 1", t1)
		f3 = r.WriteObject(ctx, "dir2/sub2a.txt", "sub content 2a", t1)
	}
	fstest.CheckItems(t, src, f1, f2, f3)

	// create archive on dst
	archiveName := "test." + extension
	createCtx := accounting.WithStatsGroup(ctx, random.String(8))
	err = create.ArchiveCreate(createCtx, dst, archiveName, src, "", "")
	require.NoError(t, err)

	// the archive upload is the only transfer
	archiveObj, err := dst.NewObject(ctx, archiveName)
	require.NoError(t, err)
	createStats := accounting.Stats(createCtx)
	assert.Equal(t, int64(1), createStats.GetTransfers())
	assert.Equal(t, archiveObj.Size(), createStats.GetBytes())

	// list archive on dst
	expected := map[string]int64{
		"file1.txt":      9,
		"dir1/":          0,
		"dir1/sub1.txt":  13,
		"dir2/":          0,
		"dir2/sub2a.txt": 14,
	}
	listFile := func(ctx context.Context, f archives.FileInfo) error {
		name := f.NameInArchive
		gotSize := f.Size()
		if f.IsDir() && !strings.HasSuffix(name, "/") {
			name += "/"
			gotSize = 0
		}
		wantSize, found := expected[name]
		assert.True(t, found, name)
		assert.Equal(t, wantSize, gotSize)
		delete(expected, name)
		return nil
	}
	err = list.ArchiveList(ctx, dst, archiveName, listFile)
	require.NoError(t, err)
	assert.Equal(t, 0, len(expected), expected)

	// clear the src
	require.NoError(t, operations.Purge(ctx, src, ""))
	require.NoError(t, src.Mkdir(ctx, ""))
	fstest.CheckItems(t, src)

	// extract dst archive back to src
	extractCtx := accounting.WithStatsGroup(ctx, random.String(8))
	err = extract.ArchiveExtract(extractCtx, src, subDir, dst, archiveName)
	require.NoError(t, err)

	// the extracted files are the only transfers
	extractStats := accounting.Stats(extractCtx)
	assert.Equal(t, int64(3), extractStats.GetTransfers())
	assert.Equal(t, f1.Size+f2.Size+f3.Size, extractStats.GetBytes())

	// check files on src are restored from the archive on dst
	items := []fstest.Item{f1, f2, f3}
	if subDir != "" {
		for i := range items {
			item := &items[i]
			item.Path = subDir + "/" + item.Path
		}
	}
	fstest.CheckListingWithPrecision(t, src, items, nil, fs.ModTimeNotSupported)
}

// test archiving to stdout when no destination is given
func TestArchiveStdout(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)

	f1 := r.WriteObject(ctx, "file1.txt", "content 1", t1)
	f2 := r.WriteObject(ctx, "dir1/sub1.txt", "sub content 1", t1)
	fstest.CheckItems(t, r.Fremote, f1, f2)

	// redirect stdout into a file on the local fs
	archiveName := "stdout.zip"
	require.NoError(t, r.Flocal.Mkdir(ctx, ""))
	out, err := os.Create(filepath.Join(r.LocalName, archiveName))
	require.NoError(t, err)
	oldStdout := os.Stdout
	os.Stdout = out
	err = create.ArchiveCreate(ctx, nil, "", r.Fremote, "zip", "")
	os.Stdout = oldStdout
	require.NoError(t, out.Close())
	require.NoError(t, err)

	// check the archive written to stdout is readable
	expected := map[string]bool{
		"file1.txt":     true,
		"dir1/":         true,
		"dir1/sub1.txt": true,
	}
	listFile := func(ctx context.Context, f archives.FileInfo) error {
		name := f.NameInArchive
		if f.IsDir() && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		assert.True(t, expected[name], name)
		delete(expected, name)
		return nil
	}
	err = list.ArchiveList(ctx, r.Flocal, archiveName, listFile)
	require.NoError(t, err)
	assert.Equal(t, 0, len(expected), expected)
}

func TestArchiveZipLocalHeaders(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	contents := map[string]string{
		"a.txt":         "hello\n",
		"c.txt":         "bye\n",
		"signature.bin": "before PK\x07\x08 after",
		"empty.txt":     "",
		"dir/file.txt":  "nested file",
	}
	for name, content := range contents {
		r.WriteFile(name, content, t1)
	}
	require.NoError(t, create.ArchiveCreate(ctx, r.Fremote, "test.zip", r.Flocal, "", ""))
	obj, err := r.Fremote.NewObject(ctx, "test.zip")
	require.NoError(t, err)
	rc, err := obj.Open(ctx)
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	require.Len(t, zr.File, len(contents)+1)
	var offset int64
	for _, entry := range zr.File {
		t.Run(entry.Name, func(t *testing.T) {
			header := data[offset : offset+30]
			require.Equal(t, []byte("PK\x03\x04"), header[:4])
			method := binary.LittleEndian.Uint16(header[8:10])
			flags := binary.LittleEndian.Uint16(header[6:8])
			crc := binary.LittleEndian.Uint32(header[14:18])
			compressed := binary.LittleEndian.Uint32(header[18:22])
			size := binary.LittleEndian.Uint32(header[22:26])
			assert.Zero(t, flags&8, "local header must not require a data descriptor")
			assert.Equal(t, uint32(entry.CompressedSize64), compressed)
			if entry.FileInfo().IsDir() {
				assert.Equal(t, uint16(zip.Store), method)
				assert.Zero(t, crc)
				assert.Zero(t, size)
				return
			}
			content, found := contents[entry.Name]
			require.True(t, found)
			assert.Equal(t, uint16(zip.Deflate), method)
			assert.Equal(t, crc32.ChecksumIEEE([]byte(content)), crc)
			assert.Equal(t, uint32(len(content)), size)
			rc, err := entry.Open()
			require.NoError(t, err)
			got, err := io.ReadAll(rc)
			require.NoError(t, err)
			require.NoError(t, rc.Close())
			assert.Equal(t, content, string(got))
		})
		start, err := entry.DataOffset()
		require.NoError(t, err)
		offset = start + int64(entry.CompressedSize64)
		if entry.Flags&8 != 0 {
			offset += 16
		}
	}
	assert.Equal(t, []byte("PK\x01\x02"), data[offset:offset+4], "file data must be followed by the central directory")
}

func testArchive(t *testing.T) {
	var extensions = []string{
		"zip",
		"tar",
		"tar.gz",
		"tar.bz2",
		"tar.lz",
		"tar.lz4",
		"tar.xz",
		"tar.zst",
		"tar.br",
		"tar.sz",
		"tar.mz",
	}
	for _, extension := range extensions {
		t.Run(extension, func(t *testing.T) {
			for _, subDir := range []string{"", "subdir"} {
				name := subDir
				if name == "" {
					name = "root"
				}
				t.Run(name, func(t *testing.T) {
					t.Run("local", func(t *testing.T) {
						testArchiveRemote(t, true, name, extension)
					})
					t.Run("remote", func(t *testing.T) {
						testArchiveRemote(t, false, name, extension)
					})
				})
			}
		})
	}
}

func TestIntegration(t *testing.T) {
	testArchive(t)
}

// craftZip builds an in-memory zip archive with the given entries, returning
// it as a string. The entry names are written verbatim so they can include
// crafted path traversal sequences that the archive create command would
// never produce from real files.
func craftZip(t *testing.T, entries []struct{ name, content string }) string {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
		require.NoError(t, err)
		_, err = w.Write([]byte(e.content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.String()
}

// TestExtractPathTraversal checks that a crafted archive whose entries try to
// escape the destination directory with ".." components is rejected and does
// not write anything outside the destination (GHSA-4vr5-p2gc-h23p).
func TestExtractPathTraversal(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		entry string
	}{
		{name: "forward slash", entry: "../escaped.txt"},
		{name: "backslash", entry: `..\escaped.txt`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fstest.NewRun(t)

			zipData := craftZip(t, []struct{ name, content string }{
				{"safe.txt", "safe content"},
				{tc.entry, "escaped content"},
			})
			r.WriteObject(ctx, "malicious.zip", zipData, t1)

			// Extract into a subdirectory so a successful escape would land
			// in "safe/escaped.txt", a sibling of the "safe/prefix" target.
			err := extract.ArchiveExtract(ctx, r.Flocal, "safe/prefix", r.Fremote, "malicious.zip")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "..")

			// Nothing should have escaped the destination directory.
			for _, escaped := range []string{"safe/escaped.txt", "escaped.txt"} {
				_, err := r.Flocal.NewObject(ctx, escaped)
				assert.ErrorIs(t, err, fs.ErrorObjectNotFound, escaped)
			}
		})
	}
}

func TestMemory(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("skipping as -remote is set")
	}

	// Reset -remote to point to :memory:
	oldFstestRemoteName := fstest.RemoteName
	remoteName := ":memory:"
	fstest.RemoteName = &remoteName
	defer func() {
		fstest.RemoteName = oldFstestRemoteName
	}()
	fstest.ResetRun()

	testArchive(t)
}
