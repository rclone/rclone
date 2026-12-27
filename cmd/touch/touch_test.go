package touch

import (
	"context"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/require"
)

var (
	t1 = fstest.Time("2017-02-03T04:05:06.499999999Z")
)

func checkFile(t *testing.T, r fs.Fs, path string, content string) {
	timeAtrFromFlags, err := timeOfTouch()
	require.NoError(t, err)
	file1 := fstest.NewItem(path, content, timeAtrFromFlags)
	fstest.CheckItems(t, r, file1)
}

func TestParseTimeArgument(t *testing.T) {
	oldLocalTime := localTime
	localTime = false
	t.Cleanup(func() {
		localTime = oldLocalTime
	})

	for _, test := range []struct {
		in   string
		want time.Time
	}{
		{"171030", fstest.Time("2017-10-30T00:00:00Z")},
		{"2024-05-01", fstest.Time("2024-05-01T00:00:00Z")},
		{"2024-05-01T12:00:00", fstest.Time("2024-05-01T12:00:00Z")},
		{"2024-05-01T12:00:00.123456789", fstest.Time("2024-05-01T12:00:00.123456789Z")},
		{"2024-05-01T12:00:00Z", fstest.Time("2024-05-01T12:00:00Z")},
		{"2024-05-01T12:00:00.123456789Z", fstest.Time("2024-05-01T12:00:00.123456789Z")},
	} {
		t.Run(test.in, func(t *testing.T) {
			got, err := parseTimeArgument(test.in)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

func TestTouchOneFile(t *testing.T) {
	r := fstest.NewRun(t)

	err := Touch(context.Background(), r.Fremote, "newFile")
	require.NoError(t, err)
	_, err = r.Fremote.NewObject(context.Background(), "newFile")
	require.NoError(t, err)
}

func TestTouchWithNoCreateFlag(t *testing.T) {
	r := fstest.NewRun(t)

	notCreateNewFile = true
	err := Touch(context.Background(), r.Fremote, "newFile")
	require.NoError(t, err)
	_, err = r.Fremote.NewObject(context.Background(), "newFile")
	require.Error(t, err)
	notCreateNewFile = false
}

func TestTouchWithTimestamp(t *testing.T) {
	r := fstest.NewRun(t)

	timeAsArgument = "060102"
	srcFileName := "oldFile"
	err := Touch(context.Background(), r.Fremote, srcFileName)
	require.NoError(t, err)
	checkFile(t, r.Fremote, srcFileName, "")
}

func TestTouchWithLongerTimestamp(t *testing.T) {
	r := fstest.NewRun(t)

	timeAsArgument = "2006-01-02T15:04:05"
	srcFileName := "oldFile"
	err := Touch(context.Background(), r.Fremote, srcFileName)
	require.NoError(t, err)
	checkFile(t, r.Fremote, srcFileName, "")
}

func TestTouchUpdateTimestamp(t *testing.T) {
	r := fstest.NewRun(t)

	srcFileName := "a"
	content := "aaa"
	file1 := r.WriteObject(context.Background(), srcFileName, content, t1)
	r.CheckRemoteItems(t, file1)

	timeAsArgument = "121212"
	err := Touch(context.Background(), r.Fremote, "a")
	require.NoError(t, err)
	checkFile(t, r.Fremote, srcFileName, content)
}

func TestTouchUpdateTimestampWithCFlag(t *testing.T) {
	r := fstest.NewRun(t)

	srcFileName := "a"
	content := "aaa"
	file1 := r.WriteObject(context.Background(), srcFileName, content, t1)
	r.CheckRemoteItems(t, file1)

	notCreateNewFile = true
	timeAsArgument = "121212"
	err := Touch(context.Background(), r.Fremote, "a")
	require.NoError(t, err)
	checkFile(t, r.Fremote, srcFileName, content)
	notCreateNewFile = false
}

func TestTouchCreateMultipleDirAndFile(t *testing.T) {
	r := fstest.NewRun(t)

	longPath := "a/b/c.txt"
	err := Touch(context.Background(), r.Fremote, longPath)
	require.NoError(t, err)
	file1 := fstest.NewItem("a/b/c.txt", "", t1)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1}, []string{"a", "a/b"}, fs.ModTimeNotSupported)
}

func TestTouchEmptyName(t *testing.T) {
	r := fstest.NewRun(t)

	err := Touch(context.Background(), r.Fremote, "")
	require.NoError(t, err)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{}, fs.ModTimeNotSupported)
}

func TestTouchEmptyDir(t *testing.T) {
	r := fstest.NewRun(t)

	err := r.Fremote.Mkdir(context.Background(), "a")
	require.NoError(t, err)
	err = Touch(context.Background(), r.Fremote, "a")
	require.NoError(t, err)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{}, []string{"a"}, fs.ModTimeNotSupported)
}

func TestTouchDirWithFiles(t *testing.T) {
	r := fstest.NewRun(t)

	err := r.Fremote.Mkdir(context.Background(), "a")
	require.NoError(t, err)
	file1 := r.WriteObject(context.Background(), "a/f1", "111", t1)
	file2 := r.WriteObject(context.Background(), "a/f2", "222", t1)
	err = Touch(context.Background(), r.Fremote, "a")
	require.NoError(t, err)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file2}, []string{"a"}, fs.ModTimeNotSupported)
}

func TestRecursiveTouchDirWithFiles(t *testing.T) {
	r := fstest.NewRun(t)

	err := r.Fremote.Mkdir(context.Background(), "a/b/c")
	require.NoError(t, err)
	file1 := r.WriteObject(context.Background(), "a/f1", "111", t1)
	file2 := r.WriteObject(context.Background(), "a/b/f2", "222", t1)
	file3 := r.WriteObject(context.Background(), "a/b/c/f3", "333", t1)
	recursive = true
	err = Touch(context.Background(), r.Fremote, "a")
	recursive = false
	require.NoError(t, err)
	fstest.CheckListingWithPrecision(t, r.Fremote, []fstest.Item{file1, file2, file3}, []string{"a", "a/b", "a/b/c"}, fs.ModTimeNotSupported)
}

func TestTouchDirRootedFilter(t *testing.T) {
	r := fstest.NewRun(t)
	ctx, fi := filter.AddConfig(context.Background())
	require.NoError(t, fi.Add(false, "/keep.txt"))

	oldRecursive, oldTime := recursive, timeAsArgument
	t.Cleanup(func() {
		recursive, timeAsArgument = oldRecursive, oldTime
	})
	recursive = true
	timeAsArgument = "2024-01-02T03:04:05Z"
	keep := r.WriteObject(ctx, "dir/keep.txt", "top", t1)
	nested := r.WriteObject(ctx, "dir/sub/keep.txt", "nested", t1)

	dir := fspath.JoinRootPath(fs.ConfigStringFull(r.Fremote), "dir")
	f, remote := newFsDst([]string{dir})
	require.NoError(t, touch(ctx, f, remote, dir))
	nested.ModTime = fstest.Time(timeAsArgument)
	r.CheckRemoteItems(t, keep, nested)
}

func TestTouchWithMetadata(t *testing.T) {
	r := fstest.NewRun(t)
	ctx := context.Background()
	features := r.Fremote.Features()
	if !features.UserMetadata {
		t.Skip("Skipping metadata test; backend does not support user metadata")
	}

	ci := fs.GetConfig(ctx)
	origMetadata := ci.Metadata
	origMetadataSet := ci.MetadataSet
	t.Cleanup(func() {
		ci.Metadata = origMetadata
		ci.MetadataSet = origMetadataSet
	})

	ci.Metadata = true
	ci.MetadataSet = fs.Metadata{
		"testkey": "testvalue",
	}

	err := Touch(ctx, r.Fremote, "metaFile")
	require.NoError(t, err)

	o, err := r.Fremote.NewObject(ctx, "metaFile")
	require.NoError(t, err)
	fstest.CheckEntryMetadata(ctx, t, r.Fremote, o, ci.MetadataSet)
}
