package tree

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/a8m/tree"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTree(t *testing.T) {
	fstest.Initialise()

	buf := new(bytes.Buffer)

	f, err := fs.NewFs(context.Background(), "testfiles")
	require.NoError(t, err)
	err = Tree(f, buf, new(tree.Options))
	require.NoError(t, err)
	assert.Equal(t, `/
├── file1
├── file2
├── file3
└── subdir
    ├── file4
    └── file5

1 directories, 5 files
`, buf.String())
}

func TestTreeDirsOnly(t *testing.T) {
	fstest.Initialise()

	buf := new(bytes.Buffer)

	f, err := fs.NewFs(context.Background(), "testfiles")
	require.NoError(t, err)
	err = Tree(f, buf, &tree.Options{DirsOnly: true})
	require.NoError(t, err)
	assert.Equal(t, `/
└── subdir

1 directories
`, buf.String())
}

func TestTreeNoFiles(t *testing.T) {
	fstest.Initialise()

	buf := new(bytes.Buffer)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", "b"), 0777))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "c"), 0777))
	f, err := fs.NewFs(context.Background(), dir)
	require.NoError(t, err)
	err = Tree(f, buf, new(tree.Options))
	require.NoError(t, err)
	assert.Equal(t, `/
├── a
│   └── b
└── c

3 directories, 0 files
`, buf.String())
}
