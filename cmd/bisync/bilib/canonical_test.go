package bilib

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/require"
)

const testNameMax = 255

func testSession(t *testing.T, root1, root2 string) string {
	t.Helper()
	fs1, err := mockfs.NewFs(context.Background(), "local", root1, nil)
	require.NoError(t, err)
	fs2, err := mockfs.NewFs(context.Background(), "local", root2, nil)
	require.NoError(t, err)
	return SessionName(fs1, fs2)
}

func TestSessionNameShortUnchanged(t *testing.T) {
	fs1, err := mockfs.NewFs(context.Background(), "local", "/left", nil)
	require.NoError(t, err)
	fs2, err := mockfs.NewFs(context.Background(), "local", "/right", nil)
	require.NoError(t, err)
	want := StripHexString(CanonicalPath(FsPath(fs1))) + ".." + StripHexString(CanonicalPath(FsPath(fs2)))
	require.Equal(t, want, SessionName(fs1, fs2))
}

func TestSessionNameLongFitsAllSuffixes(t *testing.T) {
	name := testSession(t, "/"+strings.Repeat("a", 121), "/"+strings.Repeat("b", 121))
	suffixes := []string{
		".path1.lst", ".path2.lst",
		".path1.lst-new", ".path2.lst-new",
		".path1.lst-old", ".path2.lst-old",
		".path1.lst-err", ".path2.lst-err",
		".path1.lst-dry", ".path2.lst-dry",
		".path1.lst-dry-new", ".path2.lst-dry-new",
		".path1.lst-dry-old", ".path2.lst-dry-old",
		".path1.lst-dry-err", ".path2.lst-dry-err",
		".lck", ".copy1to2.que", ".copy2to1.que", ".delete1.que", ".delete2.que",
	}
	for _, suffix := range suffixes {
		require.LessOrEqual(t, len(name+suffix), testNameMax, "suffix %q", suffix)
	}
}

func TestBasePathUsesShortSessionName(t *testing.T) {
	fs1, err := mockfs.NewFs(context.Background(), "local", "/"+strings.Repeat("a", 121), nil)
	require.NoError(t, err)
	fs2, err := mockfs.NewFs(context.Background(), "local", "/"+strings.Repeat("b", 121), nil)
	require.NoError(t, err)
	workdir := t.TempDir()
	basePath := BasePath(context.Background(), workdir, fs1, fs2)
	require.Equal(t, workdir, filepath.Dir(basePath))
	require.Equal(t, SessionName(fs1, fs2), filepath.Base(basePath))
	require.LessOrEqual(t, len(filepath.Base(basePath)+".path1.lst-dry-new"), testNameMax)
}

func TestSessionNameLongDeterministicAndDistinct(t *testing.T) {
	root1 := "/" + strings.Repeat("a", 121)
	root2 := "/" + strings.Repeat("b", 120) + "x"
	name := testSession(t, root1, root2)
	require.Equal(t, name, testSession(t, root1, root2))
	other := testSession(t, root1, "/"+strings.Repeat("b", 120)+"y")
	require.NotEqual(t, name, other)
}

func TestSessionNameLongMultibyte(t *testing.T) {
	name := testSession(t, "/"+strings.Repeat("界", 100), "/"+strings.Repeat("測", 100))
	require.LessOrEqual(t, len(name+".path1.lst-dry-new"), testNameMax)
	require.True(t, utf8.ValidString(name))
}
