package gitannex

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/stretchr/testify/require"
)

func newAsyncTestState(t *testing.T, layout layoutMode) (*testState, string) {
	t.Helper()
	h := makeTestState(t)
	h.readLineTimeout = 3 * time.Second
	remote := t.TempDir()
	h.server.configRcloneRemoteName = ":local:"
	h.server.configPrefix = filepath.ToSlash(remote)
	h.server.configRcloneLayout = string(layout)
	h.server.configsDone = true
	return h, remote
}

func startAsyncTestServer(t *testing.T, h *testState) {
	t.Helper()
	h.startServer()
	h.requireReadLineExact("VERSION 1")
	h.requireWriteLine("EXTENSIONS INFO ASYNC")
	h.requireReadLineExact("EXTENSIONS ASYNC")
}

func writeAsyncTestFile(t *testing.T, data string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "file with spaces")
	require.NoError(t, os.WriteFile(name, []byte(data), 0600))
	return name
}

func requireAsyncFile(t *testing.T, name, data string) {
	t.Helper()
	got, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, data, string(got))
}

func finishAsyncTestServer(t *testing.T, h *testState) {
	t.Helper()
	require.NoError(t, h.mockStdinW.Close())
	require.NoError(t, h.waitServer())
}

func TestAsyncRoutesDirhashReplies(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeMixed)
	fileA := writeAsyncTestFile(t, "content for A")
	fileB := writeAsyncTestFile(t, "content for B")
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 TRANSFER STORE keyA " + fileA)
	h.requireReadLineExact("J 1 DIRHASH keyA")
	h.requireWriteLine("J 2 TRANSFER STORE keyB " + fileB)
	h.requireReadLineExact("J 2 DIRHASH keyB")

	h.requireWriteLine("J 2 VALUE bb/bb/")
	h.requireReadLineExact("J 2 TRANSFER-SUCCESS STORE keyB")
	requireAsyncFile(t, filepath.Join(remote, "bb", "bb", "keyB"), "content for B")
	_, err := os.Stat(filepath.Join(remote, "aa", "aa", "keyA"))
	require.True(t, os.IsNotExist(err))

	h.requireWriteLine("J 1 VALUE aa/aa/")
	h.requireReadLineExact("J 1 TRANSFER-SUCCESS STORE keyA")
	requireAsyncFile(t, filepath.Join(remote, "aa", "aa", "keyA"), "content for A")
	finishAsyncTestServer(t, h)
}

type asyncBlockingFs struct {
	fs.Fs
	features *fs.Features
	entered  chan struct{}
	released chan struct{}
	returned chan struct{}
	closed   <-chan struct{}
	once     sync.Once
}

func (f *asyncBlockingFs) Features() *fs.Features { return f.features }

func (f *asyncBlockingFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if src.Remote() == "keyA" {
		f.once.Do(func() { close(f.entered) })
		defer close(f.returned)
		select {
		case <-f.released:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.closed:
			return nil, io.ErrClosedPipe
		}
	}
	return f.Fs.Put(ctx, in, src, options...)
}

func blockAsyncStore(t *testing.T, h *testState, remote string) *asyncBlockingFs {
	t.Helper()
	remoteName := ":local:" + filepath.ToSlash(remote)
	backend, err := fs.NewFs(context.Background(), remoteName)
	require.NoError(t, err)
	features := *backend.Features()
	// Force CopyFile through Put and preserve the requested object name.
	features.Copy = nil
	features.Move = nil
	f := &asyncBlockingFs{
		Fs: backend, features: &features,
		entered: make(chan struct{}), released: make(chan struct{}), returned: make(chan struct{}),
		closed: h.closed,
	}
	cache.Put(remoteName, f)
	t.Cleanup(func() {
		select {
		case <-f.released:
		default:
			close(f.released)
		}
		cache.Put(remoteName, backend)
	})
	return f
}

func requireAsyncSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal(message)
	}
}

func TestAsyncTransfersOverlapAndOrderByJob(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeNodir)
	backend := blockAsyncStore(t, h, remote)
	fileA := writeAsyncTestFile(t, "content for A")
	fileB := writeAsyncTestFile(t, "content for B")
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 TRANSFER STORE keyA " + fileA)
	requireAsyncSignal(t, backend.entered, "first transfer did not enter backend Put")
	h.requireWriteLine("J 1 CHECKPRESENT keyA")
	h.requireWriteLine("J 2 TRANSFER STORE keyB " + fileB)
	h.requireReadLineExact("J 2 TRANSFER-SUCCESS STORE keyB")
	requireAsyncFile(t, filepath.Join(remote, "keyB"), "content for B")
	select {
	case <-backend.returned:
		t.Fatal("first backend Put returned before its gate was released")
	default:
	}

	close(backend.released)
	h.requireReadLineExact("J 1 TRANSFER-SUCCESS STORE keyA")
	h.requireReadLineExact("J 1 CHECKPRESENT-SUCCESS keyA")
	requireAsyncFile(t, filepath.Join(remote, "keyA"), "content for A")

	retrieved := filepath.Join(t.TempDir(), "retrieved file")
	h.requireWriteLine("J 1 TRANSFER RETRIEVE keyA " + retrieved)
	h.requireReadLineExact("J 1 TRANSFER-SUCCESS RETRIEVE keyA")
	requireAsyncFile(t, retrieved, "content for A")
	h.requireWriteLine("J 1 REMOVE keyA")
	h.requireReadLineExact("J 1 REMOVE-SUCCESS keyA")
	h.requireWriteLine("J 1 CHECKPRESENT keyA")
	h.requireReadLineExact("J 1 CHECKPRESENT-FAILURE keyA")
	_, err := os.Stat(filepath.Join(remote, "keyA"))
	require.True(t, os.IsNotExist(err))
	finishAsyncTestServer(t, h)
}

func TestAsyncPrepareSharesConfigs(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeNodir)
	h.server.configsDone = false
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 PREPARE")
	h.requireReadLineExact("J 1 GETCONFIG rcloneremotename")
	h.requireWriteLine("J 2 PREPARE")
	h.requireWriteLine("J 1 VALUE :local:")
	h.requireReadLineExact("J 1 GETCONFIG rcloneprefix")
	h.requireWriteLine("J 1 VALUE " + filepath.ToSlash(remote))
	h.requireReadLineExact("J 1 GETCONFIG rclonelayout")
	h.requireWriteLine("J 1 VALUE nodir")
	require.ElementsMatch(t, []string{"J 1 PREPARE-SUCCESS\n", "J 2 PREPARE-SUCCESS\n"},
		[]string{h.requireReadLine(), h.requireReadLine()})
	h.requireWriteLine("J 3 CHECKPRESENT missing")
	h.requireReadLineExact("J 3 CHECKPRESENT-FAILURE missing")
	finishAsyncTestServer(t, h)
}

func TestAsyncFailureIsolated(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeNodir)
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 TRANSFER STORE missing " + filepath.Join(t.TempDir(), "missing"))
	line := h.requireReadLine()
	require.True(t, strings.HasPrefix(line, "J 1 TRANSFER-FAILURE STORE missing "), line)
	h.requireWriteLine("J 2 FUTURE-REQUEST argument")
	h.requireReadLineExact("J 2 UNSUPPORTED-REQUEST")
	file := writeAsyncTestFile(t, "still working")
	h.requireWriteLine("J 3 TRANSFER STORE good " + file)
	h.requireReadLineExact("J 3 TRANSFER-SUCCESS STORE good")
	requireAsyncFile(t, filepath.Join(remote, "good"), "still working")
	h.requireWriteLine("J 1 CHECKPRESENT good")
	h.requireReadLineExact("J 1 CHECKPRESENT-SUCCESS good")
	finishAsyncTestServer(t, h)
}

func TestAsyncOutputLines(t *testing.T) {
	h, _ := newAsyncTestState(t, layoutModeNodir)
	startAsyncTestServer(t, h)
	const jobs = 32
	want := make(map[string]bool, jobs)
	for id := 1; id <= jobs; id++ {
		h.requireWriteLine(fmt.Sprintf("J %d GETCOST", id))
		want[fmt.Sprintf("J %d COST 200\n", id)] = true
	}
	for range jobs {
		line := h.requireReadLine()
		require.True(t, want[line], "unexpected or duplicate output line: %q", line)
		delete(want, line)
	}
	require.Empty(t, want)
	finishAsyncTestServer(t, h)
}

func TestAsyncStopWhileQueryPending(t *testing.T) {
	for _, stop := range []string{"EOF", "ERROR stopping jobs"} {
		t.Run(stop, func(t *testing.T) {
			h, _ := newAsyncTestState(t, layoutModeMixed)
			startAsyncTestServer(t, h)
			h.requireWriteLine("J 1 CHECKPRESENT keyA")
			h.requireReadLineExact("J 1 DIRHASH keyA")
			h.requireWriteLine("J 2 CHECKPRESENT keyB")
			h.requireReadLineExact("J 2 DIRHASH keyB")
			if stop == "EOF" {
				require.NoError(t, h.mockStdinW.Close())
				require.NoError(t, h.waitServer())
			} else {
				h.requireWriteLine(stop)
				require.ErrorContains(t, h.waitServer(), "stopping jobs")
			}
		})
	}
}

func TestAsyncStopCancelsBackend(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeNodir)
	backend := blockAsyncStore(t, h, remote)
	file := writeAsyncTestFile(t, "cancel this transfer")
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 TRANSFER STORE keyA " + file)
	requireAsyncSignal(t, backend.entered, "transfer did not enter backend Put")
	require.NoError(t, h.mockStdinW.Close())
	require.NoError(t, h.waitServer())
	requireAsyncSignal(t, backend.returned, "backend Put did not observe cancellation")
	_, err := os.Stat(filepath.Join(remote, "keyA"))
	require.True(t, os.IsNotExist(err))
}
