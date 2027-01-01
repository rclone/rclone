package union

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/union/upstream"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type concurrentOpenObject struct {
	fs.Object
	barrier chan struct{}
}

func (o *concurrentOpenObject) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	// Neither Open can return until both calls have reached the upstream.
	select {
	case o.barrier <- struct{}{}:
	case <-o.barrier:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return o.Object.Open(ctx, options...)
}

func TestObjectOpenConcurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src := &concurrentOpenObject{
		Object:  mockobject.New("file").WithContent([]byte("ab"), mockobject.SeekModeNone),
		barrier: make(chan struct{}),
	}
	o := &Object{Object: new(upstream.Fs).WrapObject(src)}

	// A cancelled Open must not block subsequent requests.
	cancelled, stop := context.WithCancel(ctx)
	stop()
	_, err := o.Open(cancelled)
	require.ErrorIs(t, err, context.Canceled)

	var wg sync.WaitGroup
	for i := range int64(2) {
		wg.Go(func() {
			rc, err := o.Open(ctx, &fs.RangeOption{Start: i, End: i})
			if !assert.NoError(t, err) {
				return
			}
			data, err := io.ReadAll(rc)
			assert.NoError(t, rc.Close())
			assert.NoError(t, err)
			assert.Equal(t, "ab"[i:i+1], string(data))
		})
	}
	wg.Wait()
}

func TestObjectOpenDuringUpdate(t *testing.T) {
	f := new(upstream.Fs)
	wrap := func(contents string) *Object {
		src := mockobject.New("file").WithContent([]byte(contents), mockobject.SeekModeNone)
		return &Object{Object: f.WrapObject(src)}
	}
	o, replacement := wrap("old"), wrap("new")
	// Exercise the replacement of a read-only object under -race.
	var wg sync.WaitGroup
	wg.Go(func() { o.update(replacement) })
	rc, err := o.Open(t.Context())
	wg.Wait()
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	assert.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Contains(t, []string{"old", "new"}, string(data))
}
