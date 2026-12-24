package combine

import (
	"context"
	"fmt"
	"os"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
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

func TestAboutSameVolumeDeduplicated(t *testing.T) {
	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	m := configmap.Simple{
		"upstreams": fmt.Sprintf("photos=%s videos=%s", dir1, dir2),
	}
	combineFs, err := NewFs(ctx, "test", "", m)
	require.NoError(t, err)

	localFs, err := fs.NewFs(ctx, dir1)
	require.NoError(t, err)
	localFs2, err := fs.NewFs(ctx, dir2)
	require.NoError(t, err)
	assert.Equal(t, fs.AboutVolumeGroup(localFs), fs.AboutVolumeGroup(localFs2))

	localAbout := localFs.Features().About
	require.NotNil(t, localAbout)
	localUsage, err := localAbout(ctx)
	require.NoError(t, err)

	combineAbout := combineFs.Features().About
	require.NotNil(t, combineAbout)
	combineUsage, err := combineAbout(ctx)
	require.NoError(t, err)

	require.NotNil(t, localUsage.Total)
	require.NotNil(t, combineUsage.Total)
	assert.NotEqual(t, *localUsage.Total*2, *combineUsage.Total, "Total must not double-count the volume")
	localUsageAfter, err := localAbout(ctx)
	require.NoError(t, err)
	require.NotNil(t, localUsageAfter.Total)
	assert.Equal(t, *localUsageAfter.Total, *combineUsage.Total, "Total should count shared volume once")
}

func TestAboutDistinctVolumesSummed(t *testing.T) {
	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := "/dev/shm"
	if _, err := os.Stat(dir2); err != nil {
		t.Skipf("skipping distinct volume test: %v", err)
	}
	m := configmap.Simple{
		"upstreams": fmt.Sprintf("a=%s b=%s", dir1, dir2),
	}
	combineFs, err := NewFs(ctx, "test", "", m)
	require.NoError(t, err)

	local1, err := fs.NewFs(ctx, dir1)
	require.NoError(t, err)
	local2, err := fs.NewFs(ctx, dir2)
	require.NoError(t, err)
	usage1, err := local1.Features().About(ctx)
	require.NoError(t, err)
	usage2, err := local2.Features().About(ctx)
	require.NoError(t, err)

	group1 := fs.AboutVolumeGroup(local1)
	group2 := fs.AboutVolumeGroup(local2)
	if group1 == group2 {
		t.Skip("test dirs are on the same volume")
	}

	combineAbout := combineFs.Features().About
	require.NotNil(t, combineAbout)
	combineUsage, err := combineAbout(ctx)
	require.NoError(t, err)

	require.NotNil(t, usage1.Total)
	require.NotNil(t, usage2.Total)
	require.NotNil(t, combineUsage.Total)
	expected := *usage1.Total + *usage2.Total
	assert.Equal(t, expected, *combineUsage.Total)
}
