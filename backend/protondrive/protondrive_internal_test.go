//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package protondrive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rclone/rclone/backend/protondrive/sdk/fakeproton"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var protonDriveAppVersionPattern = regexp.MustCompile(`(?i)^external-drive(-[a-z_]+)+@[0-9]+\.[0-9]+\.[0-9]+(\.[0-9]+)?-((stable|beta|RC|alpha)(([.-]?\d+)*)?)?([.-]?dev)?(\+.*)?$`)

func TestProtonDriveAppVersionFromRcloneVersion(t *testing.T) {
	testCases := []struct {
		name          string
		rcloneVersion string
		want          string
	}{
		{
			name:          "release",
			rcloneVersion: "v1.73.5",
			want:          "external-drive-rclone@1.73.5-stable",
		},
		{
			name:          "dev build",
			rcloneVersion: "v1.74.0-DEV",
			want:          "external-drive-rclone@1.74.0-dev",
		},
		{
			name:          "beta build with extra metadata",
			rcloneVersion: "v1.74.0-beta.9519.990f33f2a.fix-protondrive-sdk-2026",
			want:          "external-drive-rclone@1.74.0-beta.9519+990f33f2a.fix-protondrive-sdk-2026",
		},
		{
			name:          "beta build with unsanitized branch name",
			rcloneVersion: "v1.74.0-beta.9519.990f33f2a.fix/protondrive-sdk-2026",
			want:          "external-drive-rclone@1.74.0-beta.9519+990f33f2a.fix-protondrive-sdk-2026",
		},
		{
			name:          "invalid version falls back to stable",
			rcloneVersion: "not-a-version",
			want:          "external-drive-rclone@1.0.0-stable",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			got := protonDriveAppVersionFromRcloneVersion(testCase.rcloneVersion)

			if got != testCase.want {
				t.Fatalf("unexpected app version: got %q, want %q", got, testCase.want)
			}
			if !protonDriveAppVersionPattern.MatchString(got) {
				t.Fatalf("app version %q does not match Proton pattern", got)
			}
		})
	}
}

// withFakeTime runs test without really waiting for timers
func withFakeTime(t *testing.T, test func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		// The time starts in 2000, before the signature of the modulus used
		// for logging in was made
		time.Sleep(30 * 365 * 24 * time.Hour)
		test(t)
	})
}

// newFakeServer makes the backend use a new fake server
func newFakeServer(t *testing.T) *fakeproton.Server {
	server := fakeproton.New()
	oldTransport := newTransport
	newTransport = func(context.Context) http.RoundTripper { return server }
	t.Cleanup(func() { newTransport = oldTransport })
	return server
}

// newFakeFs makes an Fs. Those with another name are like another device.
func newFakeFs(t *testing.T, name, root string, options configmap.Simple) *Fs {
	m := configmap.Simple{
		"username": fakeproton.Username,
		"password": obscure.MustObscure(fakeproton.Password),
		"encoding": "Slash,LeftSpace,RightSpace,InvalidUtf8,Dot",

		"original_file_size": "true",
		"enable_caching":     "true",
	}
	maps.Copy(m, options)
	f, err := NewFs(context.Background(), name, root, m)
	if err != nil {
		require.Equal(t, fs.ErrorIsFile, err)
	}
	t.Cleanup(func() { _ = f.(*Fs).Shutdown(context.Background()) })
	return f.(*Fs)
}

func put(t *testing.T, f *Fs, remote, content string) fs.Object {
	o, err := f.Put(context.Background(), strings.NewReader(content), object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, nil))
	require.NoError(t, err)
	return o
}

func names(t *testing.T, f *Fs, dir string) []string {
	entries, err := f.List(context.Background(), dir)
	require.NoError(t, err)
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Remote())
	}
	slices.Sort(names)
	return names
}

func read(t *testing.T, o fs.Object, options ...fs.OpenOption) string {
	in, err := o.Open(context.Background(), options...)
	require.NoError(t, err)
	content, err := io.ReadAll(in)
	require.NoError(t, err)
	require.NoError(t, in.Close())
	return string(content)
}

func TestPut(t *testing.T) {
	ctx := context.Background()
	server := newFakeServer(t)
	f := newFakeFs(t, "f", "", nil)
	require.NoError(t, f.Mkdir(ctx, "dir/sub"))
	server.ResetRequests()
	for i := range 20 {
		put(t, f, fmt.Sprintf("dir/%d", i), "old")
	}
	assert.Zero(t, server.Requests("GET /drive/v2/volumes/*/folders/*/children"), "new files need no listing")

	old, err := f.NewObject(ctx, "dir/3")
	require.NoError(t, err)
	o := put(t, f, "dir/3", "replaced")
	assert.Equal(t, old.(*Object).ID(), o.(*Object).ID())
	assert.Equal(t, "replaced", read(t, o))
	assert.Len(t, names(t, f, "dir"), 21)
	_, err = f.Put(ctx, strings.NewReader("x"), object.NewStaticObjectInfo("dir/sub", time.Now(), 1, true, nil, nil))
	assert.ErrorIs(t, err, fs.ErrorIsDir)

	file := newFakeFs(t, "f", "dir/3", nil)
	assert.Equal(t, "dir", file.Root())
}

func TestSharedConnection(t *testing.T) {
	ctx := context.Background()
	server := newFakeServer(t)
	a, b := newFakeFs(t, "a", "", nil), newFakeFs(t, "a", "dir", nil)
	assert.Same(t, a.drive, b.drive)
	assert.Equal(t, 1, server.Logins())
	assert.NotSame(t, a.drive, newFakeFs(t, "b", "", nil).drive)
	put(t, b, "file", "1")
	assert.Equal(t, []string{"dir/file"}, names(t, a, "dir"))

	require.NoError(t, a.Shutdown(ctx))
	require.NoError(t, a.Shutdown(ctx))
	assert.Equal(t, []string{"file"}, names(t, b, ""))
	require.NoError(t, b.Shutdown(ctx))
	assert.NotContains(t, drives, a.key)
}

func TestCaching(t *testing.T) {
	const metadata = "POST /drive/v2/volumes/*/links"
	server := newFakeServer(t)
	for _, caching := range []string{"true", "false"} {
		f := newFakeFs(t, "f", "", configmap.Simple{"enable_caching": caching})
		put(t, f, "dir/file", "1")
		names(t, f, "dir")
		server.ResetRequests()
		names(t, f, "dir")
		assert.Equal(t, caching == "true", server.Requests(metadata) == 0, caching)
	}
}

func TestChangesByOthers(t *testing.T) { withFakeTime(t, testChangesByOthers) }

func testChangesByOthers(t *testing.T) {
	ctx := context.Background()
	newFakeServer(t)
	other := newFakeFs(t, "other", "", nil)
	put(t, other, "dir/changed", "1")
	renamed := put(t, other, "dir/renamed", "1")
	removed := put(t, other, "dir/removed", "1")
	cached := newFakeFs(t, "cached", "", nil)
	uncached := newFakeFs(t, "uncached", "", configmap.Simple{"enable_caching": "false"})
	assert.Len(t, names(t, cached, "dir"), 3)
	assert.Len(t, names(t, uncached, "dir"), 3)

	put(t, other, "dir/changed", "changed")
	put(t, other, "dir/created", "1")
	_, err := other.Move(ctx, renamed, "dir/new name")
	require.NoError(t, err)
	require.NoError(t, removed.Remove(ctx))

	sizes := func(f *Fs) map[string]int64 {
		entries, err := f.List(ctx, "dir")
		require.NoError(t, err)
		sizes := map[string]int64{}
		for _, entry := range entries {
			sizes[entry.Remote()] = entry.Size()
		}
		return sizes
	}
	want := map[string]int64{"dir/changed": 7, "dir/new name": 1, "dir/created": 1}
	assert.Equal(t, want, sizes(uncached))
	assert.Eventually(t, func() bool { return maps.Equal(want, sizes(cached)) }, 10*time.Minute, time.Second)
}

// The cache doesn't know about the changes yet here
func TestChangingOutdatedFiles(t *testing.T) {
	ctx := context.Background()
	newFakeServer(t)
	f, other := newFakeFs(t, "f", "", nil), newFakeFs(t, "other", "", nil)
	moved, updated := put(t, f, "dir/moved", "1"), put(t, f, "dir/updated", "1")
	assert.Len(t, names(t, f, "dir"), 2) // caches them

	theirs, err := other.NewObject(ctx, "dir/moved")
	require.NoError(t, err)
	_, err = other.Move(ctx, theirs, "elsewhere/new name")
	require.NoError(t, err)
	put(t, other, "dir/updated", "by other")

	_, err = f.Move(ctx, moved, "dir/moved")
	require.NoError(t, err)
	content := "by f"
	require.NoError(t, updated.Update(ctx, strings.NewReader(content), object.NewStaticObjectInfo("dir/updated", time.Now(), int64(len(content)), true, nil, nil)))
	for _, f := range []*Fs{f, newFakeFs(t, "new", "", nil)} {
		assert.Equal(t, []string{"dir/moved", "dir/updated"}, names(t, f, "dir"))
		assert.Empty(t, names(t, f, "elsewhere"))
		o, err := f.NewObject(ctx, "dir/updated")
		require.NoError(t, err)
		assert.Equal(t, content, read(t, o))
	}
}

// A folder can be deleted between finding and listing it
func TestListDeletedFolder(t *testing.T) {
	ctx := context.Background()
	newFakeServer(t)
	f, other := newFakeFs(t, "f", "", nil), newFakeFs(t, "other", "", nil)
	require.NoError(t, f.Mkdir(ctx, "dir"))
	assert.Empty(t, names(t, f, "dir"))
	require.NoError(t, other.Purge(ctx, "dir"))
	_, err := f.List(ctx, "dir")
	assert.Equal(t, fs.ErrorDirNotFound, err)
	_, err = f.NewObject(ctx, "dir/file")
	assert.Equal(t, fs.ErrorObjectNotFound, err)
}

func TestMoveConflicts(t *testing.T) {
	ctx := context.Background()
	newFakeServer(t)
	f := newFakeFs(t, "f", "", nil)
	// Neither the new name in the old folder nor the old name in the new
	// folder is free, but one of them may be
	for _, tc := range []struct {
		taken []string
		ok    bool
	}{
		{nil, true},
		{[]string{"a/new"}, true},
		{[]string{"b/old"}, true},
		{[]string{"a/new", "b/old"}, false},
		{[]string{"b/new"}, false},
		{[]string{"a/new", "b/new"}, false},
	} {
		src := put(t, f, "a/old", "content")
		require.NoError(t, f.Mkdir(ctx, "b"))
		for _, remote := range tc.taken {
			put(t, f, remote, "taken")
		}
		o, err := f.Move(ctx, src, "b/new")
		f.DirCacheFlush()
		want := append([]string{}, tc.taken...)
		if tc.ok {
			require.NoError(t, err, tc.taken)
			assert.Equal(t, "content", read(t, o))
			want = append(want, "b/new")
		} else {
			assert.Equal(t, fs.ErrorCantMove, err)
			want = append(want, "a/old")
		}
		slices.Sort(want)
		assert.Equal(t, want, append(names(t, f, "a"), names(t, f, "b")...))
		require.NoError(t, f.Purge(ctx, "a"))
		require.NoError(t, f.Purge(ctx, "b"))
	}
}

func TestDrafts(t *testing.T) {
	ctx := context.Background()
	server := newFakeServer(t)
	other := newFakeFs(t, "other", "", nil)
	reading, stop := make(chan struct{}), make(chan struct{})
	defer close(stop)
	go func() {
		in := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), readerFunc(func([]byte) (int, error) {
			close(reading)
			<-stop
			return 0, io.EOF
		}))
		_, _ = other.Put(ctx, in, object.NewStaticObjectInfo("file", time.Now(), 6<<20, true, nil, nil))
	}()
	<-reading
	require.Equal(t, 1, server.Drafts())

	f := newFakeFs(t, "f", "", nil)
	info := object.NewStaticObjectInfo("file", time.Now(), 1, true, nil, nil)
	_, err := f.Put(ctx, strings.NewReader("1"), info)
	assert.ErrorContains(t, err, "a draft exists")
	replace := newFakeFs(t, "replace", "", configmap.Simple{"replace_existing_draft": "true"})
	_, err = replace.Put(ctx, strings.NewReader("1"), info)
	assert.NoError(t, err)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestServerErrors(t *testing.T) { withFakeTime(t, testServerErrors) }

func testServerErrors(t *testing.T) {
	ctx := context.Background()
	server := newFakeServer(t)
	f := newFakeFs(t, "f", "", nil)
	content := strings.Repeat("0123456789", 1<<20)
	put(t, f, "file", "x")
	o := put(t, f, "file", content)

	var mu sync.Mutex
	count := map[string]int{}
	fail := func(times int, status int) {
		clear(count)
		server.Intercept = func(req *http.Request) *http.Response {
			mu.Lock()
			defer mu.Unlock()
			key := req.Method + req.URL.String() + req.Header.Get("pm-storage-token")
			if count[key]++; count[key] > times {
				return nil
			}
			return &http.Response{
				StatusCode: status, Status: http.StatusText(status), Request: req,
				Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"1"}},
				Body:   io.NopCloser(strings.NewReader(`{"Code":1,"Error":"test"}`)),
			}
		}
	}
	defer func() { server.Intercept = nil }()
	fail(1, 429)
	assert.Equal(t, content, read(t, o))
	fail(1, 503)
	put(t, f, "file", content)
	fail(1000, 500)
	_, err := f.Put(ctx, strings.NewReader("x"), object.NewStaticObjectInfo("other", time.Now(), 1, true, nil, nil))
	assert.ErrorContains(t, err, "test")
}

// TestFakeServer runs the integration tests against a fake server
func TestFakeServer(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("skipping as -remote is set")
	}
	// Keeps the credentials out of the config of whoever runs this
	t.Setenv("RCLONE_CONFIG", "/notfound")
	newFakeServer(t)
	const name = "TestProtonDriveFake"
	fstests.Run(t, &fstests.Opt{
		RemoteName: name + ":",
		NilObject:  (*Object)(nil),
		ExtraConfig: []fstests.ExtraConfigItem{
			{Name: name, Key: "type", Value: "protondrive"},
			{Name: name, Key: "username", Value: fakeproton.Username},
			{Name: name, Key: "password", Value: obscure.MustObscure(fakeproton.Password)},
		},
		QuickTestOK: true,
	})
}
