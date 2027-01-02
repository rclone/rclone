package operations_test

import (
	"context"
	"errors"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type removeCounter struct {
	*mockobject.ContentMockObject
	removed int
}

func (o *removeCounter) Remove(ctx context.Context) error {
	o.removed++
	return nil
}

// A backend with MoveOverwrites keeps the destination if the server-side move fails
func TestMoveOverwrites(t *testing.T) {
	ctx := context.Background()
	errMove := errors.New("connection lost")
	for _, test := range []struct {
		name        string
		overwrites  bool
		content     string // of the destination
		wantRemoved int
	}{
		{name: "Default", overwrites: false, content: "old", wantRemoved: 1},
		{name: "MoveOverwrites", overwrites: true, content: "old", wantRemoved: 0},
		{name: "SameSizeAndModTime", overwrites: true, content: "new contents", wantRemoved: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, err := mockfs.NewFs(ctx, "mock", "", nil)
			require.NoError(t, err)
			src := mockobject.New("new").WithContent([]byte("new contents"), mockobject.SeekModeNone)
			src.SetFs(f)
			dst := &removeCounter{ContentMockObject: mockobject.New("current").WithContent([]byte(test.content), mockobject.SeekModeNone)}
			dst.SetFs(f)
			moves := 0
			f.Features().MoveOverwrites = test.overwrites
			f.Features().Move = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
				moves++
				assert.Equal(t, "current", remote)
				return nil, errMove
			}

			_, err = operations.Move(ctx, f, dst, "current", src)

			assert.ErrorIs(t, err, errMove)
			assert.Equal(t, 1, moves)
			assert.Equal(t, test.wantRemoved, dst.removed)
		})
	}
}
