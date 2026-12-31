package union

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObjectOpenWriteback(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx := t.Context()
	source, cache := t.TempDir(), t.TempDir()
	// Search the read-only source first, even when the cache has an older copy.
	opts := configmap.Simple{
		"upstreams":     fs.SpaceSepList{source + ":ro", cache + ":writeback"}.String(),
		"search_policy": "ff",
	}
	f, err := fs.NewFs(ctx, ":union,"+opts.String()+":")
	require.NoError(t, err)

	for _, name := range []string{"missing", "existing"} {
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(source, name)
			dst := filepath.Join(cache, name)
			require.NoError(t, os.WriteFile(src, []byte("payload"), 0600))
			if name == "existing" {
				require.NoError(t, os.WriteFile(dst, []byte("old"), 0600))
			}
			obj, err := f.NewObject(ctx, name)
			require.NoError(t, err)
			o := obj.(*Object)

			data, err := operations.ReadFile(ctx, o)
			require.NoError(t, err)
			assert.Equal(t, "payload", string(data))
			cached := o.UnWrapUpstream()
			assert.Same(t, f.(*Fs).upstreams[1], cached.UpstreamFs())

			data, err = operations.ReadFile(ctx, o)
			require.NoError(t, err)
			assert.Equal(t, "payload", string(data))
			assert.Same(t, cached, o.UnWrapUpstream())
			require.Len(t, o.candidates(), 2)
			assert.Same(t, cached, o.candidates()[1])

			// Only the cached copy is writable and it must be removed exactly once.
			require.NoError(t, o.Remove(ctx))
			assert.NoFileExists(t, dst)
			assert.FileExists(t, src)
		})
	}
}
