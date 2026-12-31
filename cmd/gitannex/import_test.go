package gitannex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// importObject is an object on a remote which can have duplicate files.
type importObject struct {
	*mockobject.ContentMockObject
	id    string
	btime string
}

func (o *importObject) ID() string { return o.id }

func (o *importObject) Metadata(ctx context.Context) (fs.Metadata, error) {
	return fs.Metadata{"btime": o.btime}, nil
}

func newImportObject(name, content, id, btime string) *importObject {
	o := mockobject.New(name).WithContent([]byte(content), mockobject.SeekModeNone)
	_ = o.SetModTime(context.Background(), time.UnixMilli(1234))
	return &importObject{o, id, btime}
}

// newDocument makes an object like a Google document, which has no known size
// or hash until it is exported.
func newDocument(name, id, btime string) *importObject {
	o := newImportObject(name, "", id, btime)
	o.SetUnknownSize(true)
	return o
}

// newTestImporter returns an importer for a remote containing objs.
func newTestImporter(t *testing.T, objs fs.DirEntries) *importer {
	f, err := mockfs.NewFs(context.Background(), "mock", "", nil)
	require.NoError(t, err)
	f.(*mockfs.Fs).SetHashes(hash.NewHashSet(hash.MD5))
	f.Features().DuplicateFiles = true
	f.Features().ListR = func(ctx context.Context, dir string, callback fs.ListRCallback) error {
		return callback(objs)
	}
	return &importer{f: f, limits: defaultExtensionLimits}
}

const (
	md5One = "f97c5d29941bfb1b2fdab0874906ab82"
	md5Two = "b8a9f715dbb64fd5c56e7783c6820a61"
	day1   = "2001-01-01T00:00:00Z"
	day2   = "2002-01-01T00:00:00.5Z"
	day3   = "2003-01-01T00:00:00Z"
)

func TestImportNames(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name string
		// set if the remote can't have duplicate files
		noDuplicates bool
		objs         fs.DirEntries
		want         map[string]string // name to key
		ids          map[string]string // name to ID
	}{
		{
			name: "Unique",
			objs: fs.DirEntries{
				newImportObject("dir/a.txt", "one", "id1", day1),
				newImportObject("b.txt", "one", "id2", day1),
				newDocument("c.docx", "id3", day1),
			},
			want: map[string]string{
				"dir/a.txt": "MD5E-s3--" + md5One + ".txt",
				"b.txt":     "MD5E-s3--" + md5One + ".txt",
				"c.docx":    "WORM--id3-1234.docx",
			},
		},
		{
			name: "OldestKeepsName",
			objs: fs.DirEntries{
				newImportObject("a.tar.gz", "two", "123456789", day2),
				newImportObject("a.tar.gz", "one", "987654321", day1),
			},
			want: map[string]string{
				"a.tar.gz":                 "MD5E-s3--" + md5One + ".tar.gz",
				"a_rclone+12345678.tar.gz": "MD5E-s3--" + md5Two + ".tar.gz",
			},
		},
		{
			name: "DocumentWithNameOfFile",
			objs: fs.DirEntries{
				newDocument("a.pptx", "doc", day2),
				newImportObject("a.pptx", "one", "file", day1),
			},
			want: map[string]string{
				"a.pptx":            "MD5E-s3--" + md5One + ".pptx",
				"a_rclone+doc.pptx": "WORM--doc-1234.pptx",
			},
		},
		{
			name: "IdenticalContentIsImportedOnce",
			objs: fs.DirEntries{
				newImportObject("a", "one", "id3", day3),
				newImportObject("a", "two", "id2", day2),
				newImportObject("a", "one", "id1", day1),
			},
			want: map[string]string{
				"a":            "MD5E-s3--" + md5One,
				"a_rclone+id2": "MD5E-s3--" + md5Two,
			},
			ids: map[string]string{"a": "id1"},
		},
		{
			name: "ShortcutNextToTarget",
			objs: fs.DirEntries{
				newDocument("a", "target", day1),
				newDocument("a", "target\tshortcut", day1),
			},
			want: map[string]string{"a": "WORM--target-1234"},
		},
		{
			name: "SameAgeAndIDPrefix",
			objs: fs.DirEntries{
				newImportObject("x.ab.c d.gz", "two", "12345678c", day1),
				newImportObject("x.ab.c d.gz", "one", "12345678b", day1),
				newDocument("x.ab.c d.gz", "12345678a", day1),
			},
			want: map[string]string{
				"x.ab.c d.gz":                  "WORM--12345678a-1234.ab.gz",
				"x.ab.c d_rclone+12345678.gz":  "MD5E-s3--" + md5One + ".gz",
				"x.ab.c d_rclone+12345678c.gz": "MD5E-s3--" + md5Two + ".gz",
			},
		},
		{
			name: "IDPrefixInUse",
			objs: fs.DirEntries{
				newImportObject("a", "one", "other", day1),
				newImportObject("a", "two", "12345678/9", day2),
				newImportObject("a_rclone+12345678", "one", "id", day1),
			},
			want: map[string]string{
				"a":                  "MD5E-s3--" + md5One,
				"a_rclone+12345678":  "MD5E-s3--" + md5One,
				"a_rclone+12345678_": "MD5E-s3--" + md5Two,
			},
		},
		{
			name: "FileWithNameOfDirectory",
			objs: fs.DirEntries{
				newImportObject("a", "one", "id1", day1),
				newImportObject("a/b/c", "two", "id2", day1),
			},
			want: map[string]string{
				"a_rclone+id1": "MD5E-s3--" + md5One,
				"a/b/c":        "MD5E-s3--" + md5Two,
			},
		},
		{
			name:         "FileWithNameOfDirectoryWithoutDuplicates",
			noDuplicates: true,
			objs: fs.DirEntries{
				newImportObject("a", "one", "id1", day1),
				newImportObject("a/b", "two", "id2", day1),
			},
			want: map[string]string{"a/b": "MD5E-s3--" + md5Two},
		},
		{
			name: "NoID",
			objs: fs.DirEntries{
				newImportObject("a", "one", "", day1),
				newImportObject("a", "two", "", day2),
				newDocument("b", "", day1),
			},
			want: map[string]string{
				"a": "MD5E-s3--" + md5One,
				"b": "WORM--92eb5ffee6ae2fec3ad71c777531578f-1234",
			},
		},
		{
			name: "LineBreak",
			objs: fs.DirEntries{newImportObject("a\nb", "one", "id1", day1)},
			want: map[string]string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			im := newTestImporter(t, test.objs)
			im.f.Features().DuplicateFiles = !test.noDuplicates
			items, err := im.list(ctx)
			require.NoError(t, err)
			got := map[string]string{}
			for name, item := range items {
				got[name] = item.key

				// Another process must find the same file by name, even if
				// they are listed in a different order.
				slices.Reverse(test.objs)
				o, err := newTestImporter(t, test.objs).find(ctx, name)
				require.NoError(t, err)
				assert.Equal(t, objectID(item.obj), objectID(o))
				key, err := im.key(ctx, o, name)
				require.NoError(t, err)
				assert.Equal(t, item.key, key)
			}
			assert.Equal(t, test.want, got)
			for name, id := range test.ids {
				assert.Equal(t, id, objectID(items[name].obj))
			}
		})
	}
}

// Git-annex would delete files missing from the listing, so it mustn't
// be told that a partial one is complete.
func TestImportListingFails(t *testing.T) {
	for _, test := range []struct {
		name string
		fail func(ctx context.Context) error
		want string
	}{
		{"ReturnsError", func(ctx context.Context) error {
			return errors.New("potato\nchips")
		}, "potato chips"},
		{"OnlyCountsError", func(ctx context.Context) error {
			_ = fs.CountError(ctx, errors.New("potato"))
			return nil
		}, "incomplete listing: potato"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := makeTestState(t)
			h.server.importer = newTestImporter(t, nil)
			h.server.importer.f.Features().ListR = func(ctx context.Context, dir string, callback fs.ListRCallback) error {
				_ = callback(fs.DirEntries{newImportObject("a", "one", "id1", day1)})
				return test.fail(ctx)
			}
			go func() { _ = h.server.run() }()

			h.requireReadLineExact("VERSION 1")
			h.requireWriteLine("LISTIMPORTABLECONTENTS")
			h.requireReadLineExact("LISTIMPORTABLECONTENTS-FAILURE " + test.want)
			h.requireWriteLine("IMPORT a")
			h.requireWriteLine("CHECKPRESENTIMPORT Key")
			h.requireReadLineExact("CHECKPRESENT-UNKNOWN Key " + test.want)
			require.NoError(t, h.mockStdinW.Close())
		})
	}
}

// Import mode has no use for the default prefix, which is where rclone stores
// content.
func TestImportDefaultPrefix(t *testing.T) {
	for _, test := range []struct{ prefix, want string }{
		{"", ""},
		{"dir", "dir"},
		{defaultRclonePrefix, defaultRclonePrefix},
	} {
		h := makeTestState(t)
		go func() { _ = h.server.run() }()

		h.requireReadLineExact("VERSION 1")
		h.requireWriteLine("PREPARE")
		h.requireReadLineExact("GETCONFIG rcloneremotename")
		h.requireWriteLine("VALUE :memory:")
		h.requireReadLineExact("GETCONFIG rcloneprefix")
		h.requireWriteLine("VALUE " + test.prefix)
		if test.prefix == "" {
			h.requireReadLineExact("GETCONFIG prefix")
			h.requireWriteLine("VALUE ")
		}
		h.requireReadLineExact("GETCONFIG rclonelayout")
		h.requireWriteLine("VALUE nodir")
		h.requireReadLineExact("PREPARE-SUCCESS")
		h.requireWriteLine("IMPORT a")
		h.requireWriteLine("CHECKPRESENTIMPORT Key")
		h.requireReadLineExact("GETGITDIR")
		h.requireWriteLine("VALUE " + t.TempDir())
		h.requireReadLineExact("CHECKPRESENT-FAILURE Key")
		assert.Equal(t, test.want, h.server.importer.f.Root())
		require.NoError(t, h.mockStdinW.Close())
	}
}

// testImport imports a tree from the remote that the tests are run against.
func testImport(t *testing.T, h *testState) {
	ctx := context.Background()
	h.preconfigureServer()
	const name = "dir/a file.tar.gz"
	item := h.fstestRun.WriteObject(ctx, name, "HELLO", fstest.Time("2001-02-03T04:05:06Z"))
	h.fstestRun.CheckRemoteItems(t, item)

	h.requireReadLineExact("VERSION 1")
	h.requireWriteLine("EXTENSIONS INFO IMPORTKEY")
	h.requireReadLineExact("EXTENSIONS IMPORTKEY")
	h.requireWriteLine("IMPORTSUPPORTED")
	h.requireReadLineExact("IMPORTSUPPORTED-SUCCESS")

	h.requireWriteLine("LISTIMPORTABLECONTENTS")
	h.requireReadLineExact("GETGITDIR")
	h.requireWriteLine("VALUE " + t.TempDir())
	line := strings.TrimSuffix(h.requireReadLine(), "\n")
	size, found := strings.CutSuffix(strings.TrimPrefix(line, "IMPORTABLECONTENT "), " "+name)
	require.True(t, found, line)
	line = strings.TrimSuffix(h.requireReadLine(), "\n")
	cid, found := strings.CutPrefix(line, "IMPORTABLECONTENTIDENTIFIER ")
	require.True(t, found, line)
	assert.True(t, strings.HasSuffix(cid, ".tar.gz"), cid)
	h.requireReadLineExact("LISTIMPORTABLECONTENTS-SUCCESS")

	h.requireWriteLine("IMPORT " + name)
	h.requireWriteLine("IMPORTKEY " + size + " " + cid)
	h.requireReadLineExact("IMPORTKEY-SUCCESS " + cid)

	h.requireWriteLine("IMPORT " + name)
	h.requireWriteLine("CHECKPRESENTIMPORT " + cid)
	h.requireReadLineExact("CHECKPRESENT-SUCCESS " + cid)
	h.requireWriteLine("IMPORT " + name)
	h.requireWriteLine("CHECKPRESENTIMPORT MD5E-s5--other.gz")
	h.requireReadLineExact("CHECKPRESENT-FAILURE MD5E-s5--other.gz")

	file := filepath.Join(t.TempDir(), "with space")
	h.requireWriteLine("IMPORT " + name)
	h.requireWriteLine("RETRIEVEIMPORT " + file)
	h.requireReadLineExact("RETRIEVEIMPORT-SUCCESS")
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "HELLO", string(content))

	// One missing file doesn't stop the server.
	h.requireWriteLine("IMPORT missing")
	h.requireWriteLine("RETRIEVEIMPORT " + file)
	line = h.requireReadLine()
	assert.True(t, strings.HasPrefix(line, "RETRIEVEIMPORT-FAILURE "), line)
	h.requireWriteLine("IMPORT missing")
	h.requireWriteLine("CHECKPRESENTIMPORT " + cid)
	h.requireReadLineExact("CHECKPRESENT-FAILURE " + cid)
	h.requireWriteLine("IMPORT dir")
	h.requireWriteLine("CHECKPRESENTIMPORT " + cid)
	h.requireReadLineExact("CHECKPRESENT-FAILURE " + cid)

	require.NoError(t, h.mockStdinW.Close())
}
