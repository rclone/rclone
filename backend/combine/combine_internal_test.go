package combine

import (
	"context"
	"fmt"
	"os"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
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

func TestAboutHybridLocal(t *testing.T) {
	ctx := t.Context()
	a, b := t.TempDir(), t.TempDir()
	local, err := fs.NewFs(ctx, a)
	require.NoError(t, err)
	if local.Features().About == nil {
		t.Skip("local quota unavailable")
	}
	u, err := local.Features().About(ctx)
	require.NoError(t, err)
	require.NotNil(t, u.Total)
	f, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s", a, b)})
	require.NoError(t, err)
	got, err := f.Features().About(ctx)
	require.NoError(t, err)
	require.NotNil(t, got.Total)
	require.Equal(t, *u.Total, *got.Total)
}

func TestAboutHybridExplicitSelection(t *testing.T) {
	ctx := t.Context()
	a, b := t.TempDir(), t.TempDir()
	local, err := fs.NewFs(ctx, a)
	require.NoError(t, err)
	if local.Features().About == nil {
		t.Skip("local quota unavailable")
	}
	u, err := local.Features().About(ctx)
	require.NoError(t, err)
	f, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s m=:memory:dir", a, b), "about_upstreams": "a a"})
	require.NoError(t, err)
	require.NotNil(t, f.Features().About)
	got, err := f.Features().About(ctx)
	require.NoError(t, err)
	require.Equal(t, *u.Total, *got.Total)
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 3)
}

func TestAboutHybridUnknownSelection(t *testing.T) {
	_, err := NewFs(t.Context(), "test", "", configmap.Simple{"upstreams": "one=:memory:dir", "about_upstreams": "missing"})
	require.ErrorContains(t, err, "missing")
}

func TestAboutHybridDistinctLocal(t *testing.T) {
	ctx := t.Context()
	a := t.TempDir()
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("no second candidate volume")
	}
	b, err := os.MkdirTemp("/dev/shm", "rclone-about-")
	if err != nil {
		t.Skip("cannot create second candidate directory")
	}
	t.Cleanup(func() { _ = os.Remove(b) })
	localA, err := fs.NewFs(ctx, a)
	require.NoError(t, err)
	localB, err := fs.NewFs(ctx, b)
	require.NoError(t, err)
	if localA.Features().About == nil || localB.Features().About == nil {
		t.Skip("local quota unavailable")
	}
	u1, err := localA.Features().About(ctx)
	require.NoError(t, err)
	u2, err := localB.Features().About(ctx)
	require.NoError(t, err)
	if fs.AboutVolumeGroup(localA) == fs.AboutVolumeGroup(localB) {
		t.Skip("candidate paths share a local volume")
	}
	f, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s", a, b), "about_upstreams": "a b"})
	require.NoError(t, err)
	got, err := f.Features().About(ctx)
	require.NoError(t, err)
	require.Equal(t, *u1.Total+*u2.Total, *got.Total)
}

// A cloud-like quota reporter: different roots may expose the same account-wide quota.
// Local Fs is embedded only to exercise combine's configured upstream routing;
// no local volume identity is exposed through this wrapper.
type fixtureQuotaFs struct {
	fs.Fs
	features *fs.Features
}

func (f *fixtureQuotaFs) Features() *fs.Features { return f.features }

func TestAboutHybridCloudSelection(t *testing.T) {
	ctx := t.Context()
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	upstreams := fmt.Sprintf("photos=%s backups=%s docs=%s", a, b, c)
	for _, tt := range []struct {
		selection string
		want      int64
		calls     int
	}{
		{"", 400, 3}, {"photos docs", 300, 2}, {"backups docs backups", 300, 2},
	} {
		t.Run(tt.selection, func(t *testing.T) {
			remote, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": upstreams, "about_upstreams": tt.selection})
			require.NoError(t, err)
			f := remote.(*Fs)
			called := 0
			for name, u := range f.upstreams {
				total := int64(100)
				if name == "docs" {
					total = 200
				}
				features := *u.f.Features()
				features.UnWrap = nil
				features.About = func(context.Context) (*fs.Usage, error) {
					called++
					return &fs.Usage{Total: fs.NewUsageValue(total), Used: fs.NewUsageValue(total / 2), Free: fs.NewUsageValue(total / 2)}, nil
				}
				u.f = &fixtureQuotaFs{Fs: u.f, features: &features}
			}
			usage, err := f.Features().About(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.want, *usage.Total)
			require.Equal(t, tt.want/2, *usage.Used)
			require.Equal(t, tt.want/2, *usage.Free)
			require.Equal(t, tt.calls, called)
			require.Nil(t, usage.Objects)
		})
	}
}

type fixtureGroupedQuotaFs struct {
	*fixtureQuotaFs
	group string
}

func (f *fixtureGroupedQuotaFs) AboutVolumeGroup() (string, error) { return f.group, nil }

func TestAboutHybridMissingGroupMember(t *testing.T) {
	ctx := t.Context()
	a, b := t.TempDir(), t.TempDir()
	remote, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s", a, b)})
	require.NoError(t, err)
	f := remote.(*Fs)
	for name, u := range f.upstreams {
		features := *u.f.Features()
		features.UnWrap = nil
		if name == "a" {
			features.About = func(context.Context) (*fs.Usage, error) { return nil, fs.ErrorDirNotFound }
		} else {
			features.About = func(context.Context) (*fs.Usage, error) { return &fs.Usage{Total: fs.NewUsageValue(int64(100))}, nil }
		}
		u.f = &fixtureGroupedQuotaFs{fixtureQuotaFs: &fixtureQuotaFs{Fs: u.f, features: &features}, group: "fixture:shared"}
	}
	for range 32 {
		usage, err := f.Features().About(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(100), *usage.Total)
	}
}

func TestAboutHybridDistinctGroupSameCapacity(t *testing.T) {
	ctx := t.Context()
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	remote, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s c=%s", a, b, c)})
	require.NoError(t, err)
	f := remote.(*Fs)
	for name, u := range f.upstreams {
		features := *u.f.Features()
		features.UnWrap = nil
		features.About = func(context.Context) (*fs.Usage, error) { return &fs.Usage{Total: fs.NewUsageValue(int64(100))}, nil }
		group := "fixture:one"
		if name == "c" {
			group = "fixture:two"
		}
		u.f = &fixtureGroupedQuotaFs{fixtureQuotaFs: &fixtureQuotaFs{Fs: u.f, features: &features}, group: group}
	}
	usage, err := f.Features().About(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(200), *usage.Total)
}

func TestAboutHybridExplicitGroupOverrides(t *testing.T) {
	ctx := t.Context()
	a, b := t.TempDir(), t.TempDir()
	remote, err := NewFs(ctx, "test", "", configmap.Simple{"upstreams": fmt.Sprintf("a=%s b=%s", a, b), "about_upstreams": "a b a"})
	require.NoError(t, err)
	f := remote.(*Fs)
	for name, u := range f.upstreams {
		features := *u.f.Features()
		features.UnWrap = nil
		total := int64(100)
		if name == "b" {
			total = 200
		}
		features.About = func(context.Context) (*fs.Usage, error) { return &fs.Usage{Total: fs.NewUsageValue(total)}, nil }
		u.f = &fixtureGroupedQuotaFs{fixtureQuotaFs: &fixtureQuotaFs{Fs: u.f, features: &features}, group: "fixture:shared-device"}
	}
	usage, err := f.Features().About(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(300), *usage.Total)
}
