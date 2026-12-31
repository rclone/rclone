package flatten

import (
	"context"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/all" // import all backends
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/transform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	t1 = fstest.Time("2001-02-03T04:05:06.499999999Z")
	t2 = fstest.Time("2011-12-25T12:59:59.123456789Z")
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

func TestNameFiles(t *testing.T) {
	exact := func(s string) string { return s }
	for _, test := range []struct {
		name    string
		remotes []string
		mode    duplicatesMode
		fold    func(string) string
		want    []file
	}{
		{
			name: "Empty",
			fold: exact,
		}, {
			name:    "NoDuplicates",
			remotes: []string{"c.txt", "a/b/b.txt", "a/a.txt"},
			fold:    exact,
			want:    []file{{"a/a.txt", "a.txt"}, {"a/b/b.txt", "b.txt"}, {"c.txt", "c.txt"}},
		}, {
			name:    "Skip",
			remotes: []string{"c/f.txt", "b/f.txt", "a/f.txt"},
			mode:    duplicatesSkip,
			fold:    exact,
			want:    []file{{"a/f.txt", "f.txt"}},
		}, {
			name:    "Rename",
			remotes: []string{"c/f.txt", "b/f.txt", "a/f.txt"},
			mode:    duplicatesRename,
			fold:    exact,
			want:    []file{{"a/f.txt", "f.txt"}, {"b/f.txt", "f-1.txt"}, {"c/f.txt", "f-2.txt"}},
		}, {
			name:    "RenameAvoidsSourceNames",
			remotes: []string{"a/f.txt", "b/f.txt", "c/f-1.txt", "d/f-1.txt"},
			mode:    duplicatesRename,
			fold:    exact,
			want:    []file{{"a/f.txt", "f.txt"}, {"b/f.txt", "f-2.txt"}, {"c/f-1.txt", "f-1.txt"}, {"d/f-1.txt", "f-1-1.txt"}},
		}, {
			name:    "CaseSensitive",
			remotes: []string{"a/F.txt", "b/f.txt"},
			mode:    duplicatesSkip,
			fold:    exact,
			want:    []file{{"a/F.txt", "F.txt"}, {"b/f.txt", "f.txt"}},
		}, {
			name:    "CaseInsensitive",
			remotes: []string{"a/F.txt", "b/f.txt", "c/f-1.TXT"},
			mode:    duplicatesRename,
			fold:    strings.ToLower,
			want:    []file{{"a/F.txt", "F.txt"}, {"b/f.txt", "f-2.txt"}, {"c/f-1.TXT", "f-1.TXT"}},
		}, {
			name:    "SamePathTwice",
			remotes: []string{"a/f.txt", "a/f.txt"},
			mode:    duplicatesRename,
			fold:    exact,
			want:    []file{{"a/f.txt", "f.txt"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, nameFiles(test.remotes, test.mode, test.fold))
		})
	}
}

func TestFlattenSkip(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	file1 := r.WriteFile("one.txt", "one", t1)
	file2 := r.WriteFile("a/two.txt", "two two", t2)
	file3 := r.WriteFile("a/b/same.txt", "first", t1)
	r.WriteFile("c/same.txt", "second file", t2)
	r.Mkdir(ctx, r.Fremote)

	require.NoError(t, flatten(ctx, r.Fremote, r.Flocal, duplicatesSkip))

	file2.Path = "two.txt"
	file3.Path = "same.txt"
	r.CheckRemoteListing(t, []fstest.Item{file1, file2, file3}, []string{})
}

func TestFlattenRename(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	file1 := r.WriteFile("a/same.txt", "first", t1)
	file2 := r.WriteFile("b/same.txt", "second file", t2)
	existing := r.WriteObject(ctx, "existing.txt", "leave me alone", t1)
	file1.Path = "same.txt"
	file2.Path = "same-1.txt"
	want := []fstest.Item{existing, file1, file2}

	require.NoError(t, flatten(ctx, r.Fremote, r.Flocal, duplicatesRename))
	r.CheckRemoteListing(t, want, []string{})

	// Running it again should not transfer anything
	if r.Fremote.Precision() == fs.ModTimeNotSupported {
		t.Skip("can't detect unchanged files without modification times")
	}
	accounting.GlobalStats().ResetCounters()
	require.NoError(t, flatten(ctx, r.Fremote, r.Flocal, duplicatesRename))
	r.CheckRemoteListing(t, want, []string{})
	assert.Equal(t, int64(0), accounting.GlobalStats().GetTransfers())
}

func TestFlattenFilter(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	r.WriteFile("a/same.txt", "excluded", t1)
	file2 := r.WriteFile("b/same.txt", "included", t2)
	r.Mkdir(ctx, r.Fremote)

	fi, err := filter.NewFilter(nil)
	require.NoError(t, err)
	require.NoError(t, fi.AddRule("- /a/**"))
	ctx = filter.ReplaceConfig(ctx, fi)

	require.NoError(t, flatten(ctx, r.Fremote, r.Flocal, duplicatesSkip))
	file2.Path = "same.txt"
	r.CheckRemoteListing(t, []fstest.Item{file2}, []string{})
}

func TestFlattenErrors(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	r := fstest.NewRun(t)
	r.WriteFile("a/changed.txt", "new contents", t2)
	file2 := r.WriteFile("b/ok.txt", "ok", t1)
	changed := r.WriteObject(ctx, "changed.txt", "old", t1)

	// One failure should be reported but not stop the other files
	ci.Immutable = true
	err := flatten(ctx, r.Fremote, r.Flocal, duplicatesSkip)
	accounting.GlobalStats().ResetErrors()
	assert.ErrorIs(t, err, fs.ErrorImmutableModified)
	file2.Path = "ok.txt"
	r.CheckRemoteListing(t, []fstest.Item{changed, file2}, []string{})
}

func TestFlattenOverlapping(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	file1 := r.WriteFile("a/one.txt", "one", t1)

	err := flatten(ctx, r.Flocal, r.Flocal, duplicatesSkip)
	assert.ErrorIs(t, err, fs.ErrorOverlapping)
	fsub, err := fs.NewFs(ctx, r.LocalName+"/flat")
	require.NoError(t, err)
	err = flatten(ctx, fsub, r.Flocal, duplicatesSkip)
	assert.ErrorIs(t, err, fs.ErrorOverlapping)
	r.CheckLocalItems(t, file1)

	// The destination may be inside the source if it is excluded
	fi, err := filter.NewFilter(nil)
	require.NoError(t, err)
	require.NoError(t, fi.AddRule("- /flat/**"))
	ctx = filter.ReplaceConfig(ctx, fi)
	require.NoError(t, flatten(ctx, fsub, r.Flocal, duplicatesSkip))
	flat := file1
	flat.Path = "flat/one.txt"
	r.CheckLocalItems(t, file1, flat)
}

func TestFlattenNameTransform(t *testing.T) {
	ctx := context.Background()
	r := fstest.NewRun(t)
	require.NoError(t, transform.SetOptions(ctx, "prefix=PREFIX"))
	defer func() {
		require.NoError(t, transform.SetOptions(ctx, ""))
	}()
	assert.ErrorContains(t, flatten(ctx, r.Fremote, r.Flocal, duplicatesSkip), "--name-transform")
}
