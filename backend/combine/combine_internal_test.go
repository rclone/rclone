package combine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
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

type recordingUpdateObject struct {
	fs.Object
	remote        string
	lastSrcRemote string
}

func (o *recordingUpdateObject) Remote() string { return o.remote }
func (o *recordingUpdateObject) String() string { return o.remote }

func (o *recordingUpdateObject) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	o.lastSrcRemote = src.Remote()
	return nil
}

func TestObjectUpdateOverridesRemote(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		root           string
		mountpoint     string
		upstreamRemote string
		srcRemote      string
	}{
		{
			name:           "combine rooted in upstream subdirectory",
			root:           "docs/dir",
			mountpoint:     "docs",
			upstreamRemote: "dir/x.bin",
			srcRemote:      "x.bin",
		},
		{
			name:           "combine rooted at root",
			root:           "",
			mountpoint:     "docs",
			upstreamRemote: "dir/x.bin",
			srcRemote:      "docs/dir/x.bin",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &upstream{
				dir:            tc.mountpoint,
				pathAdjustment: newAdjustment(tc.root, tc.mountpoint),
			}
			inner := &recordingUpdateObject{remote: tc.upstreamRemote}
			wrapped := u.newObject(inner)
			require.Equal(t, tc.srcRemote, wrapped.Remote())

			src := object.NewStaticObjectInfo(tc.srcRemote, time.Now(), 4, true, nil, nil)
			err := wrapped.Update(ctx, bytes.NewReader([]byte("data")), src)
			require.NoError(t, err)
			assert.Equal(t, tc.upstreamRemote, inner.lastSrcRemote)
		})
	}
}
