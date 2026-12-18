package combine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdjustmentDo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "mountpoint/path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "wrongpath/to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.do(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

func TestAdjustmentUndo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "mountpoint/path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "wrongmountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.undo(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

// A combine of a local directory holding file.txt and a remote that
// isn't in the config. It returns the local directory too.
func newTestCombine(ctx context.Context, t *testing.T, root string, allowUnavailable bool) (fs.Fs, string, error) {
	t.Cleanup(cache.Clear)
	good := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(good, "file.txt"), []byte("hello"), 0600))
	m := configmap.Simple{
		"type":              "combine",
		"upstreams":         `"good=` + good + `" missing=TestCombineMissingUpstream:`,
		"allow_unavailable": fmt.Sprint(allowUnavailable),
	}
	f, err := NewFs(ctx, "TestCombineUnavailable", root, m)
	return f, good, err
}

func checkUnavailableErr(t *testing.T, what string, err error) {
	t.Helper()
	require.Error(t, err, what)
	assert.Contains(t, err.Error(), "didn't find section in config file", what)
}

func TestUnavailableUpstreamNotAllowed(t *testing.T) {
	_, _, err := newTestCombine(context.Background(), t, "", false)
	checkUnavailableErr(t, "NewFs", err)
}

func TestUnavailableUpstreamRoot(t *testing.T) {
	ctx := context.Background()
	// A root inside the unavailable upstream fails
	for _, root := range []string{"missing", "missing/", "missing/dir", "missing/dir/"} {
		_, _, err := newTestCombine(ctx, t, root, true)
		checkUnavailableErr(t, "NewFs "+root, err)
	}
	// A root inside the other upstream works
	f, _, err := newTestCombine(ctx, t, "good", true)
	require.NoError(t, err)
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"file.txt"}, entryNames(entries))
}

func TestUnavailableUpstreamIsFile(t *testing.T) {
	t.Cleanup(cache.Clear)
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0600))
	m := configmap.Simple{
		"type":              "combine",
		"upstreams":         `"dir=` + dir + `" "file=` + file + `"`,
		"allow_unavailable": "true",
	}
	_, err := NewFs(context.Background(), "TestCombineIsFile", "", m)
	require.Error(t, err)
	assert.ErrorIs(t, err, fs.ErrorIsFile)
}

func TestUnavailableUpstream(t *testing.T) {
	ctx := context.Background()
	fi, good, err := newTestCombine(ctx, t, "", true)
	require.NoError(t, err)
	f := fi.(*Fs)

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"good", "missing"}, entryNames(entries))

	entries, err = f.List(ctx, "good")
	require.NoError(t, err)
	assert.Equal(t, []string{"good/file.txt"}, entryNames(entries))

	// Everything inside the unavailable upstream returns its error
	checkErr := func(what string, err error) {
		t.Helper()
		checkUnavailableErr(t, what, err)
		assert.True(t, fserrors.IsNoRetryError(err), what+": retrying can't help")
	}
	_, err = f.List(ctx, "missing")
	checkErr("List", err)
	_, err = f.NewObject(ctx, "missing/file.txt")
	checkErr("NewObject", err)
	src := object.NewStaticObjectInfo("missing/new.txt", time.Now(), 2, true, nil, nil)
	_, err = f.Put(ctx, bytes.NewBufferString("hi"), src)
	checkErr("Put", err)
	checkErr("Mkdir", f.Mkdir(ctx, "missing/dir"))
	checkErr("Rmdir", f.Rmdir(ctx, "missing"))
	checkErr("Purge", f.Purge(ctx, "missing/dir"))
	_, err = f.PublicLink(ctx, "missing/file.txt", 0, false)
	checkErr("PublicLink", err)

	// A recursive listing lists the others, then returns the error
	var listed []string
	err = f.ListR(ctx, "", func(entries fs.DirEntries) error {
		listed = append(listed, entryNames(entries)...)
		return nil
	})
	checkErr("ListR", err)
	assert.Contains(t, listed, "good/file.txt")

	// Features, hashes and precision come from the upstreams that could be created
	good0 := f.upstreams["good"].f
	assert.Equal(t, good0.Hashes(), f.Hashes())
	assert.Equal(t, good0.Precision(), f.Precision())
	assert.NotNil(t, f.Features().PutStream, "not masked by the unavailable upstream")

	// Purging the whole combine purges the others, then returns the error
	_, err = os.Stat(filepath.Join(good, "file.txt"))
	require.NoError(t, err)
	checkErr("Purge root", f.Purge(ctx, ""))
	_, err = os.Stat(filepath.Join(good, "file.txt"))
	assert.True(t, os.IsNotExist(err))
}

func TestAllUpstreamsUnavailable(t *testing.T) {
	m := configmap.Simple{
		"type":              "combine",
		"upstreams":         "b=TestCombineMissingB: a=TestCombineMissingA: c=TestCombineMissingC:",
		"allow_unavailable": "true",
	}
	// The error is always the one from the first directory by name
	for range 10 {
		_, err := NewFs(context.Background(), "TestCombineAllUnavailable", "", m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `didn't find section in config file ("TestCombineMissingA")`)
	}
}

func TestUnavailableUpstreamBadConfig(t *testing.T) {
	for _, upstreams := range []string{
		"missing=TestCombineMissingUpstream: noequals",
		"missing=TestCombineMissingUpstream: =:memory:",
		"missing=TestCombineMissingUpstream: empty=",
		"missing=TestCombineMissingUpstream: a/b=:memory:",
		"missing=TestCombineMissingUpstream: a=:memory: a=:memory:",
	} {
		m := configmap.Simple{
			"type":              "combine",
			"upstreams":         upstreams,
			"allow_unavailable": "true",
		}
		_, err := NewFs(context.Background(), "TestCombineBadConfig", "", m)
		require.Error(t, err, upstreams)
		assert.NotContains(t, err.Error(), "didn't find section in config file", upstreams)
	}
}

// cleanUpFs is a memory backend which counts calls to CleanUp
type cleanUpFs struct {
	fs.Fs
	features *fs.Features
}

var cleanUps atomic.Int64

func (c *cleanUpFs) Features() *fs.Features {
	return c.features
}

func (c *cleanUpFs) CleanUp(ctx context.Context) error {
	cleanUps.Add(1)
	return nil
}

func init() {
	fs.Register(&fs.RegInfo{
		Name:     "combinetestcleanup",
		Overview: &overview.BackendConfig{},
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			f, err := memory.NewFs(ctx, name, root, m)
			if err != nil {
				return nil, err
			}
			c := &cleanUpFs{Fs: f}
			c.features = (&fs.Features{}).Fill(ctx, c)
			return c, nil
		},
	})
}

func TestUnavailableUpstreamFeatures(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(cache.Clear)
	newCombine := func(upstreams string) *Fs {
		t.Helper()
		m := configmap.Simple{
			"type":              "combine",
			"upstreams":         upstreams + " missing=TestCombineMissingUpstream:",
			"allow_unavailable": "true",
		}
		f, err := NewFs(ctx, "TestCombineFeatures", "", m)
		require.NoError(t, err)
		return f.(*Fs)
	}

	// Features are enabled from the upstreams that could be created
	f := newCombine(`mem=:memory:TestCombineFeatures "local=` + t.TempDir() + `"`)
	assert.NotNil(t, f.Features().ListR)

	f = newCombine(`"local=` + t.TempDir() + `"`)
	require.NotNil(t, f.Features().About)
	usage, err := f.Features().About(ctx)
	require.NoError(t, err)
	assert.NotNil(t, usage.Total)

	// Cleaning up the whole combine does the others, then returns the error
	f = newCombine("clean=:combinetestcleanup:")
	require.NotNil(t, f.Features().CleanUp)
	before := cleanUps.Load()
	checkUnavailableErr(t, "CleanUp", f.Features().CleanUp(ctx))
	assert.Equal(t, before+1, cleanUps.Load(), "CleanUp of the available upstream")
}

func entryNames(entries fs.DirEntries) (names []string) {
	for _, entry := range entries {
		names = append(names, entry.Remote())
	}
	sort.Strings(names)
	return names
}
