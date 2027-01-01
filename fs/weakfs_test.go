package fs_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWeakFs(t *testing.T) {
	assert.Nil(t, fs.NewWeakFs(nil).Value())
	assert.Nil(t, fs.WeakFs{}.Value())

	f, err := mockfs.NewFs(context.Background(), "mock", "/", nil)
	require.NoError(t, err)
	w := fs.NewWeakFs(f)
	assert.Same(t, f, w.Value())

	// The WeakFs doesn't keep f alive
	collected := make(chan struct{})
	runtime.AddCleanup(f.(*mockfs.Fs), func(c chan struct{}) { close(c) }, collected)
	timeout := time.After(10 * time.Second)
	for done := false; !done; {
		runtime.GC()
		select {
		case <-collected:
			done = true
		case <-timeout:
			t.Fatal("Fs not garbage collected")
		case <-time.After(10 * time.Millisecond):
		}
	}
	assert.Nil(t, w.Value())
}
