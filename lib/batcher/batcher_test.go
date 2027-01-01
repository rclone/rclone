package batcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type (
	Result string
	Item   string
)

// blockingStringer pauses Commit in its debug log after the shutdown check.
type blockingStringer struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingStringer) String() string {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return "batcher test"
}

func TestBatcherNew(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)

	opt := Options{
		Mode:                  "async",
		Size:                  100,
		Timeout:               1 * time.Second,
		MaxBatchSize:          1000,
		DefaultTimeoutSync:    500 * time.Millisecond,
		DefaultTimeoutAsync:   10 * time.Second,
		DefaultBatchSizeAsync: 100,
	}
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) (err error) {
		return nil
	}

	b, err := New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	require.True(t, b.Batching())
	b.Shutdown()

	opt.Mode = "sync"
	b, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	require.True(t, b.Batching())
	b.Shutdown()

	opt.Mode = "off"
	b, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	require.False(t, b.Batching())
	b.Shutdown()

	opt.Mode = "bad"
	_, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.ErrorContains(t, err, "batch mode")

	opt.Mode = "async"
	opt.Size = opt.MaxBatchSize + 1
	_, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.ErrorContains(t, err, "batch size")

	opt.Mode = "sync"
	opt.Size = 0
	opt.Timeout = 0
	b, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	assert.Equal(t, ci.Transfers, b.opt.Size)
	assert.Equal(t, opt.DefaultTimeoutSync, b.opt.Timeout)
	b.Shutdown()

	opt.Mode = "async"
	opt.Size = 0
	opt.Timeout = 0
	b, err = New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	assert.Equal(t, opt.DefaultBatchSizeAsync, b.opt.Size)
	assert.Equal(t, opt.DefaultTimeoutAsync, b.opt.Timeout)
	b.Shutdown()

	// Check we get an error on commit
	_, err = b.Commit(ctx, "last", Item("last"))
	require.ErrorContains(t, err, "shutting down")

}

func TestBatcherCommit(t *testing.T) {
	ctx := context.Background()

	opt := Options{
		Mode:                  "sync",
		Size:                  3,
		Timeout:               1 * time.Second,
		MaxBatchSize:          1000,
		DefaultTimeoutSync:    500 * time.Millisecond,
		DefaultTimeoutAsync:   10 * time.Second,
		DefaultBatchSizeAsync: 100,
	}
	var wg sync.WaitGroup
	errFail := errors.New("fail")
	var commits int
	var totalSize int
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) (err error) {
		commits += 1
		totalSize += len(items)
		for i := range items {
			if items[i] == "5" {
				errors[i] = errFail
			} else {
				results[i] = Result(items[i]) + " result"
			}
		}
		return nil
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	defer b.Shutdown()

	for i := range 10 {
		wg.Add(1)
		s := fmt.Sprintf("%d", i)
		go func() {
			defer wg.Done()
			result, err := b.Commit(ctx, s, Item(s))
			if s == "5" {
				assert.True(t, errors.Is(err, errFail))
			} else {
				require.NoError(t, err)
				assert.Equal(t, Result(s+" result"), result)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 4, commits)
	assert.Equal(t, 10, totalSize)
}

func TestBatcherCommitFail(t *testing.T) {
	ctx := context.Background()

	opt := Options{
		Mode:                  "sync",
		Size:                  3,
		Timeout:               1 * time.Second,
		MaxBatchSize:          1000,
		DefaultTimeoutSync:    500 * time.Millisecond,
		DefaultTimeoutAsync:   10 * time.Second,
		DefaultBatchSizeAsync: 100,
	}
	var wg sync.WaitGroup
	errFail := errors.New("fail")
	var commits int
	var totalSize int
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) (err error) {
		commits += 1
		totalSize += len(items)
		return errFail
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	defer b.Shutdown()

	for i := range 10 {
		wg.Add(1)
		s := fmt.Sprintf("%d", i)
		go func() {
			defer wg.Done()
			_, err := b.Commit(ctx, s, Item(s))
			assert.True(t, errors.Is(err, errFail))
		}()
	}
	wg.Wait()
	assert.Equal(t, 4, commits)
	assert.Equal(t, 10, totalSize)
}

func TestBatcherCommitShutdown(t *testing.T) {
	ctx := context.Background()

	opt := Options{
		Mode:                  "sync",
		Size:                  3,
		Timeout:               1 * time.Second,
		MaxBatchSize:          1000,
		DefaultTimeoutSync:    500 * time.Millisecond,
		DefaultTimeoutAsync:   10 * time.Second,
		DefaultBatchSizeAsync: 100,
	}
	var wg sync.WaitGroup
	var commits int
	var totalSize int
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) (err error) {
		commits += 1
		totalSize += len(items)
		for i := range items {
			results[i] = Result(items[i])
		}
		return nil
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)

	for i := range 10 {
		wg.Add(1)
		s := fmt.Sprintf("%d", i)
		go func() {
			defer wg.Done()
			result, err := b.Commit(ctx, s, Item(s))
			assert.NoError(t, err)
			assert.Equal(t, Result(s), result)
		}()
	}

	time.Sleep(100 * time.Millisecond)
	b.Shutdown() // shutdown with batches outstanding

	wg.Wait()
	assert.Equal(t, 4, commits)
	assert.Equal(t, 10, totalSize)
}

func TestBatcherCommitRacingShutdown(t *testing.T) {
	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			ci := fs.GetConfig(ctx)
			oldLogLevel := ci.LogLevel
			ci.LogLevel = fs.LogLevelDebug
			defer func() { ci.LogLevel = oldLogLevel }()

			committed := make(chan struct{})
			commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) error {
				close(committed)
				for i := range items {
					results[i] = Result(items[i])
				}
				return nil
			}
			blocker := &blockingStringer{
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			b, err := New[Item, Result](ctx, blocker, commitBatch, Options{
				Mode:         mode,
				Size:         1,
				Timeout:      time.Hour,
				MaxBatchSize: 1000,
			})
			require.NoError(t, err)

			commitDone := make(chan error, 1)
			go func() {
				_, err := b.Commit(ctx, "item", Item("item"))
				commitDone <- err
			}()
			select {
			case <-blocker.started:
			case <-time.After(time.Second):
				t.Fatal("commit did not reach the admission point")
			}

			ci.LogLevel = oldLogLevel
			shutdownDone := make(chan struct{})
			go func() {
				b.Shutdown()
				close(shutdownDone)
			}()

			// Give Shutdown a chance to contend with the blocked admission.
			select {
			case <-b.closed:
			case <-time.After(100 * time.Millisecond):
			}
			close(blocker.release)

			select {
			case err := <-commitDone:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("commit hung while racing shutdown")
			}
			select {
			case <-shutdownDone:
			case <-time.After(time.Second):
				t.Fatal("shutdown hung while racing commit")
			}
			select {
			case <-committed:
			case <-time.After(time.Second):
				t.Fatal("accepted commit was dropped during shutdown")
			}
		})
	}
}

func TestBatcherCommitContextCanceledWhileWaitingToEnqueue(t *testing.T) {
	ctx := context.Background()
	commitStarted := make(chan struct{})
	releaseCommit := make(chan struct{})
	var commitStartedOnce sync.Once
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) error {
		commitStartedOnce.Do(func() { close(commitStarted) })
		<-releaseCommit
		return nil
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, Options{
		Mode:         "async",
		Size:         1,
		Timeout:      time.Hour,
		MaxBatchSize: 1000,
	})
	require.NoError(t, err)
	defer b.Shutdown()
	defer close(releaseCommit)

	_, err = b.Commit(ctx, "first", Item("first"))
	require.NoError(t, err)
	select {
	case <-commitStarted:
	case <-time.After(time.Second):
		t.Fatal("first commit did not start")
	}

	// Fill the input buffer while the first batch is being committed.
	_, err = b.Commit(ctx, "second", Item("second"))
	require.NoError(t, err)

	canceledCtx, cancel := context.WithCancel(ctx)
	commitDone := make(chan error, 1)
	go func() {
		_, err := b.Commit(canceledCtx, "third", Item("third"))
		commitDone <- err
	}()
	cancel()

	select {
	case err := <-commitDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("commit did not stop after its context was canceled")
	}
}

func TestBatcherCommitAsync(t *testing.T) {
	ctx := context.Background()

	opt := Options{
		Mode:                  "async",
		Size:                  3,
		Timeout:               1 * time.Second,
		MaxBatchSize:          1000,
		DefaultTimeoutSync:    500 * time.Millisecond,
		DefaultTimeoutAsync:   10 * time.Second,
		DefaultBatchSizeAsync: 100,
	}
	var wg sync.WaitGroup
	errFail := errors.New("fail")
	var commits atomic.Int32
	var totalSize atomic.Int32
	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) (err error) {
		wg.Add(1)
		defer wg.Done()
		// t.Logf("commit %d", len(items))
		commits.Add(1)
		totalSize.Add(int32(len(items)))
		for i := range items {
			if items[i] == "5" {
				errors[i] = errFail
			} else {
				results[i] = Result(items[i]) + " result"
			}
		}
		return nil
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, opt)
	require.NoError(t, err)
	defer b.Shutdown()

	for i := range 10 {
		wg.Add(1)
		s := fmt.Sprintf("%d", i)
		go func() {
			defer wg.Done()
			result, err := b.Commit(ctx, s, Item(s))
			// Async just returns straight away
			require.NoError(t, err)
			assert.Equal(t, Result(""), result)
		}()
	}
	time.Sleep(2 * time.Second) // wait for batch timeout - needed with async
	wg.Wait()

	assert.Equal(t, int32(4), commits.Load())
	assert.Equal(t, int32(10), totalSize.Load())
}

func TestBatcherShutdownLog(t *testing.T) {
	ctx := context.Background()
	ci := fs.GetConfig(ctx)
	oldLogLevel := ci.LogLevel
	ci.LogLevel = fs.LogLevelDebug
	defer func() { ci.LogLevel = oldLogLevel }()
	var buf bytes.Buffer
	fs.SetLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	defer fs.SetLogger(slog.Default().Handler())

	commitBatch := func(ctx context.Context, items []Item, results []Result, errors []error) error {
		return nil
	}
	b, err := New[Item, Result](ctx, nil, commitBatch, Options{
		Mode:         "async",
		Size:         10,
		Timeout:      time.Hour,
		MaxBatchSize: 1000,
	})
	require.NoError(t, err)
	_, err = b.Commit(ctx, "item", Item("item"))
	require.NoError(t, err)
	b.Shutdown()

	assert.Regexp(t, `(?s)Committing uploads - please wait\.\.\..*Committed async batch.*Committing uploads - done`, buf.String())
}

// testBackend is a backend whose batcher refers to it
type testBackend struct {
	batcher *Batcher[Item, Result]
	items   atomic.Int32
}

func (f *testBackend) commitBatch(ctx context.Context, items []Item, results []Result, errors []error) error {
	f.items.Add(int32(len(items)))
	for i := range items {
		results[i] = Result(items[i])
	}
	return nil
}

func newTestBackend(t *testing.T, mode string) *testBackend {
	f := &testBackend{}
	var err error
	f.batcher, err = New(context.Background(), f, f.commitBatch, Options{
		Mode:         mode,
		Size:         3,
		Timeout:      10 * time.Millisecond,
		MaxBatchSize: 1000,
	})
	require.NoError(t, err)
	return f
}

// The batcher only runs while it has work to do, and starts again
// when more arrives.
func TestBatcherIdle(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"sync", "async"} {
		t.Run(mode, func(t *testing.T) {
			f := newTestBackend(t, mode)
			b := f.batcher
			running := func() bool {
				b.admitMu.Lock()
				defer b.admitMu.Unlock()
				return b.running
			}
			assert.False(t, running(), "running before any commits")

			for round := range 3 {
				for i := range 5 {
					_, err := b.Commit(ctx, "item", Item(fmt.Sprint(i)))
					require.NoError(t, err)
				}
				assert.Eventually(t, func() bool { return !running() }, 5*time.Second, time.Millisecond, "still running when idle")
				assert.Equal(t, int32(5*(round+1)), f.items.Load())
			}

			// Shutdown when idle doesn't wait, and refuses more commits
			b.Shutdown()
			_, err := b.Commit(ctx, "item", Item("late"))
			assert.Error(t, err)
		})
	}
}

// A backend whose batcher refers to it can be garbage collected once
// its batches have been committed.
func TestBatcherIdleCanBeCollected(t *testing.T) {
	ctx := context.Background()
	collected := make(chan struct{})
	func() {
		f := newTestBackend(t, "async")
		_, err := f.batcher.Commit(ctx, "item", Item("item"))
		require.NoError(t, err)
		runtime.AddCleanup(f, func(chan struct{}) { close(collected) }, collected)
	}()
	for range 200 {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("idle backend was not garbage collected")
}
