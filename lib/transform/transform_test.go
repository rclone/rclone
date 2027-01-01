package transform

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sync tests are in fs/sync/sync_transform_test.go to avoid import cycle issues

func newOptions(s ...string) (context.Context, error) {
	ctx := context.Background()
	err := SetOptions(ctx, s...)
	return ctx, err
}

func TestPath(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"", ""},
		{"toe/toe/toe", "tictactoe/tictactoe/tictactoe"},
		{"a/b/c", "tictaca/tictacb/tictacc"},
	} {
		ctx, err := newOptions("all,prefix=tac", "all,prefix=tic")
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

func TestFileTagOnFile(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"a/b/c.txt", "a/b/1c.txt"},
	} {
		ctx, err := newOptions("file,prefix=1")
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

func TestDirTagOnFile(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"a/b/c.txt", "1a/1b/c.txt"},
	} {
		ctx, err := newOptions("dir,prefix=1")
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

func TestAllTag(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"a/b/c.txt", "1a/1b/1c.txt"},
	} {
		ctx, err := newOptions("all,prefix=1")
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

func TestFileTagOnDir(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"a/b", "a/b"},
	} {
		ctx, err := newOptions("file,prefix=1")
		require.NoError(t, err)

		got := Path(ctx, test.path, true)
		assert.Equal(t, test.want, got)
	}
}

func TestDirTagOnDir(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"a/b", "1a/1b"},
	} {
		ctx, err := newOptions("dir,prefix=1")
		require.NoError(t, err)

		got := Path(ctx, test.path, true)
		assert.Equal(t, test.want, got)
	}
}

// The date in the name comes from the clock when Path runs, so the test
// accepts the date before and after the call (a minute can end between them).
func TestDate(t *testing.T) {
	const path = "stories/The Quick Brown Fox!.txt"
	for _, test := range []struct {
		flag   string
		layout string
	}{
		{"date=-{YYYYMMDD}", "20060102"},
		{"date=-{macfriendlytime}", "2006-01-02 0304PM"},
	} {
		ctx, err := newOptions(test.flag)
		require.NoError(t, err)

		before := time.Now().Local()
		got := Path(ctx, path, false)
		after := time.Now().Local()
		assert.Contains(t, []string{path + "-" + before.Format(test.layout), path + "-" + after.Format(test.layout)}, got, test.flag)
	}
}

func TestVarious(t *testing.T) {
	for _, test := range []struct {
		path  string
		want  string
		flags []string
	}{
		{"stories/The Quick Brown Fox!.txt", "STORIES/THE QUICK BROWN FOX!.TXT", []string{"all,uppercase"}},
		{"stories/The Quick Brown Fox!.txt", "stories/The Slow Brown Turtle!.txt", []string{"all,replace=Fox:Turtle", "all,replace=Quick:Slow"}},
		{"stories/The Quick Brown Fox!.txt", "c3Rvcmllcw==/VGhlIFF1aWNrIEJyb3duIEZveCEudHh0", []string{"all,base64encode"}},
		{"c3Rvcmllcw==/VGhlIFF1aWNrIEJyb3duIEZveCEudHh0", "stories/The Quick Brown Fox!.txt", []string{"all,base64decode"}},
		{"stories/The Quick Brown 🦊 Fox Went to the Café!.txt", "stories/The Quick Brown 🦊 Fox Went to the Café!.txt", []string{"all,nfc"}},
		{"stories/The Quick Brown 🦊 Fox Went to the Café!.txt", "stories/The Quick Brown 🦊 Fox Went to the Café!.txt", []string{"all,nfd"}},
		{"stories/The Quick Brown 🦊 Fox!.txt", "stories/The Quick Brown  Fox!.txt", []string{"all,ascii"}},
		{"stories/The Quick Brown 🦊 Fox!.txt", "stories/The+Quick+Brown+%F0%9F%A6%8A+Fox%21.txt", []string{"all,url"}},
		{"stories/The Quick Brown Fox!.txt", "stories/The Quick Brown Fox!", []string{"all,trimsuffix=.txt"}},
		{"stories/The Quick Brown Fox!.txt", "OLD_stories/OLD_The Quick Brown Fox!.txt", []string{"all,prefix=OLD_"}},
		{"stories/The Quick Brown 🦊 Fox Went to the Café!.txt", "stories/The Quick Brown _ Fox Went to the Caf_!.txt", []string{"all,charmap=ISO-8859-7"}},
		{"stories/The Quick Brown Fox: A Memoir [draft].txt", "stories/The Quick Brown Fox： A Memoir ［draft］.txt", []string{"all,encoder=Colon,SquareBracket"}},
		{"stories/The Quick Brown 🦊 Fox Went to the Café!.txt", "stories/The Quick Brown 🦊 Fox", []string{"all,truncate=21"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором байтов больше, чем символов.txt", []string{"truncate=70"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором байтов больше, чем символ", []string{"truncate=60"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором байтов больше, чем символов.txt", []string{"truncate_bytes=300"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором бай", []string{"truncate_bytes=70"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором байтов больше, чем си.txt", []string{"truncate_keep_extension=60"}},
		{"stories/Вот русское предложение, в котором байтов больше, чем символов.txt", "stories/Вот русское предложение, в котором б.txt", []string{"truncate_bytes_keep_extension=70"}},
		// the extension alone exceeds the limit, so there is nothing valid to return
		{"stories/photo.jpeg", "stories/photo.jpeg", []string{"all,truncate_keep_extension=3"}},
		{"stories/a.tar.gz", "stories/a.tar.gz", []string{"all,truncate_keep_extension=2"}},
		// a failed transform falls back to the original name at the top level too,
		// where the segment-count check cannot detect it
		{"photo.jpeg", "photo.jpeg", []string{"all,truncate_keep_extension=3"}},
		{"a.tar.gz", "a.tar.gz", []string{"all,truncate_keep_extension=2"}},
		{"photo.jpeg", "photo.jpeg", []string{"truncate_keep_extension=3"}},
		{"a.tar.gz", "a.tar.gz", []string{"truncate_keep_extension=2"}},
		{"stories/The Quick Brown Fox!.txt", "stories/The Quick Brown Fox!.txt", []string{"all,command=echo"}},
		{"stories/The Quick Brown Fox!.txt", "ababababababab/ababab ababababab ababababab ababab!abababab", []string{"all,regex=[\\.\\w]/ab"}},
	} {
		ctx, err := newOptions(test.flags...)
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

// A name which transforms to "." or ".." must stay a name and not change where
// the file ends up.
func TestDotSegments(t *testing.T) {
	for _, test := range []struct {
		path  string
		want  string
		isDir bool
		flags []string
	}{
		{"Li4=/ZXZpbA==", "‛．‛．/evil", false, []string{"all,base64decode"}},
		{"Li4=/ZXZpbA==", "‛．‛．/evil", true, []string{"all,base64decode"}},
		{"Lg==/ZXZpbA==", "‛．/evil", false, []string{"all,base64decode"}},
		{"c2FmZQ==/Li4=/ZXZpbA==", "safe/‛．‛．/evil", false, []string{"all,base64decode"}},
		{"Li4=", "‛．‛．", true, []string{"all,base64decode"}},
		{"Li4=", "‛．‛．", false, []string{"base64decode"}},
		{"Lg==", "‛．", false, []string{"base64decode"}},
		{"dir/Li4=", "dir/‛．‛．", false, []string{"base64decode"}},
		{"．．/evil", "‛．‛．/evil", false, []string{"all,decoder=Dot"}},
		{"UP/evil", "‛．‛．/evil", false, []string{"dir,replace=UP:.."}},
		{"UP/evil", "x‛．‛．/xevil", false, []string{"all,replace=UP:..", "all,prefix=x"}},
		{"Li4u", "...", false, []string{"base64decode"}},
	} {
		ctx, err := newOptions(test.flags...)
		require.NoError(t, err)

		got := Path(ctx, test.path, test.isDir)
		assert.Equal(t, test.want, got, "%q %v", test.path, test.flags)

		// It must still be a name after the backend has encoded it, and
		// be listed under the same name or sync won't match it. A later
		// transform can stop the quoting being canonical, so don't
		// expect the name to be the same then.
		for _, enc := range []encoder.MultiEncoder{encoder.EncodeRaw, encoder.EncodeZero, encoder.Base, encoder.Display &^ encoder.EncodeDot, encoder.Standard} {
			native := enc.FromStandardPath(got)
			for seg := range strings.SplitSeq(native, "/") {
				assert.NotContains(t, []string{".", ".."}, seg, "%q with encoding %v", got, enc)
			}
			if len(test.flags) == 1 {
				assert.Equal(t, got, enc.ToStandardPath(native), "encoding %v", enc)
			}
		}
	}
}

func TestTitlecase(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{"hello world.txt", "Hello World.txt"},
		{"a dir/my report v2.pdf", "A Dir/My Report V2.pdf"},
		{"ÉCOLE été", "École Été"},
	} {
		ctx, err := newOptions("all,titlecase")
		require.NoError(t, err)

		got := Path(ctx, test.path, false)
		assert.Equal(t, test.want, got)
	}
}

func TestInvalidRegex(t *testing.T) {
	for _, test := range []struct {
		path  string
		isDir bool
		flags []string
	}{
		{"file.txt", false, []string{"regex=[/x"}},
		{"dir/file.txt", false, []string{"all,regex=[/x"}},
		{"dir/sub", true, []string{"all,regex=[/x"}},
		{"file.txt", false, []string{"prefix=a_", "regex=[/x"}},
	} {
		ctx, _ := fs.AddConfig(context.Background())
		require.NoError(t, SetOptions(ctx, test.flags...))

		got := Path(ctx, test.path, test.isDir)
		assert.Equal(t, test.path, got)
	}
}

func TestParseErrorKeepsOriginalName(t *testing.T) {
	for _, test := range []struct {
		path  string
		isDir bool
		flags []string
	}{
		{"file.txt", false, []string{"prefix=a_", "index"}},
		{"dir/file.txt", false, []string{"all,prefix=a_", "unknown"}},
		{"dir/sub", true, []string{"all,prefix=a_", "index"}},
	} {
		ctx, _ := fs.AddConfig(context.Background())
		err := SetOptions(ctx, test.flags...)
		require.Error(t, err)

		opt, err := getOptions(ctx)
		require.Error(t, err)
		assert.Nil(t, opt)

		got := Path(ctx, test.path, test.isDir)
		assert.Equal(t, test.path, got)
	}
}
