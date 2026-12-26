//go:build linux

package local

import (
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rfs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// notified collects what ChangeNotify reports
type notified struct {
	mu      sync.Mutex
	changes map[change]struct{}
}

func (n *notified) notify(remote string, entryType rfs.EntryType) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.changes[change{remote, entryType}] = struct{}{}
}

// take returns the changes so far and forgets them
func (n *notified) take() map[change]struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	changes := n.changes
	n.changes = map[change]struct{}{}
	return changes
}

// waitFor waits for a change to be reported
func (n *notified) waitFor(t *testing.T, remote string, entryType rfs.EntryType) {
	t.Helper()
	require.Eventually(t, func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		_, found := n.changes[change{remote, entryType}]
		return found
	}, 10*time.Second, time.Millisecond, "%q %v", remote, entryType)
}

// newChangeNotifyFs makes an Fs on a new directory with ChangeNotify enabled
func newChangeNotifyFs(t *testing.T) *Fs {
	f, err := NewFs(context.Background(), "local", filepath.Join(t.TempDir(), "root"), configmap.Simple{"change_notify": "true"})
	require.NoError(t, err)
	require.NoError(t, f.Mkdir(context.Background(), ""))
	return f.(*Fs)
}

// startChangeNotify starts ChangeNotify and waits for it to be watching
func startChangeNotify(t *testing.T, f *Fs) (n *notified, pollInterval chan time.Duration) {
	n = &notified{changes: map[change]struct{}{}}
	pollInterval = make(chan time.Duration)
	f.Features().ChangeNotify(context.Background(), n.notify, pollInterval)
	t.Cleanup(func() { close(pollInterval) })
	pollInterval <- 5 * time.Millisecond
	// This is received once the watches have been added
	pollInterval <- 5 * time.Millisecond
	return n, pollInterval
}

func TestChangeNotifyNeedsOption(t *testing.T) {
	f, err := NewFs(context.Background(), "local", t.TempDir(), configmap.Simple{})
	require.NoError(t, err)
	assert.Nil(t, f.Features().ChangeNotify)
	assert.NotNil(t, newChangeNotifyFs(t).Features().ChangeNotify)
}

func TestChangeNotify(t *testing.T) {
	f := newChangeNotifyFs(t)
	outside := t.TempDir()
	osPath := func(remote string) string { return filepath.Join(f.root, remote) }
	write := func(osPath string) { require.NoError(t, os.WriteFile(osPath, []byte("hello"), 0o666)) }
	require.NoError(t, os.MkdirAll(osPath("a/b"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "in/sub"), 0o777))
	n, pollInterval := startChangeNotify(t, f)

	const file, dir = rfs.EntryObject, rfs.EntryDirectory
	for _, test := range []struct {
		name   string
		do     func()
		remote string
		want   rfs.EntryType
	}{
		{"create", func() { write(osPath("a/b/file")) }, "a/b/file", file},
		{"update", func() { write(osPath("a/b/file")) }, "a/b/file", file},
		{"set modtime", func() { require.NoError(t, os.Chtimes(osPath("a/b/file"), time.Unix(1, 0), time.Unix(1, 0))) }, "a/b/file", file},
		{"rename from", func() { require.NoError(t, os.Rename(osPath("a/b/file"), osPath("file"))) }, "a/b/file", file},
		{"rename to", func() { require.NoError(t, os.Rename(osPath("file"), osPath("file2"))) }, "file2", file},
		{"remove", func() { require.NoError(t, os.Remove(osPath("file2"))) }, "file2", file},
		{"mkdir", func() { require.NoError(t, os.MkdirAll(osPath("x/y/z"), 0o777)) }, "x/y/z", dir},
		{"in new directory", func() { write(osPath("x/y/z/file")) }, "x/y/z/file", file},
		{"rename directory", func() { require.NoError(t, os.Rename(osPath("x"), osPath("a/x"))) }, "a/x", dir},
		{"in renamed directory", func() { write(osPath("a/x/y/z/file")) }, "a/x/y/z/file", file},
		{"move directory in", func() { require.NoError(t, os.Rename(filepath.Join(outside, "in"), osPath("in"))) }, "in/sub", dir},
		{"in moved in directory", func() { write(osPath("in/sub/file")) }, "in/sub/file", file},
		{"move directory out", func() { require.NoError(t, os.Rename(osPath("in"), filepath.Join(outside, "out"))) }, "in", dir},
		{"rmdir", func() { require.NoError(t, os.RemoveAll(osPath("a/x"))) }, "a/x", dir},
		{"encoded name", func() { write(osPath("quote\u201B\uFF0F")) }, f.cleanRemote("", "quote\u201B\uFF0F"), file},
	} {
		t.Run(test.name, func(t *testing.T) {
			n.take()
			test.do()
			n.waitFor(t, test.remote, test.want)
		})
	}

	t.Run("moved out directory isn't watched", func(t *testing.T) {
		n.take()
		write(filepath.Join(outside, "out/sub/file2"))
		write(osPath("after"))
		n.waitFor(t, "after", file)
		assert.NotContains(t, n.take(), change{"in/sub/file2", file})
	})

	t.Run("root replaced", func(t *testing.T) {
		require.NoError(t, os.Rename(f.root, filepath.Join(outside, "root")))
		n.waitFor(t, "", dir)
		require.NoError(t, os.MkdirAll(osPath("new"), 0o777))
		n.waitFor(t, "new", dir)
		write(osPath("new/file"))
		n.waitFor(t, "new/file", file)
	})

	t.Run("disabled", func(t *testing.T) {
		pollInterval <- 0
		pollInterval <- 0
		n.take()
		write(osPath("new/file2"))
		time.Sleep(50 * time.Millisecond)
		assert.Empty(t, n.take())
		pollInterval <- 5 * time.Millisecond
		pollInterval <- 5 * time.Millisecond
		write(osPath("new/file3"))
		n.waitFor(t, "new/file3", file)
	})
}

// newDirWatcher makes a dirWatcher which only does what the test tells it to
func newDirWatcher(t *testing.T, f *Fs) (*dirWatcher, *notified) {
	n := &notified{changes: map[change]struct{}{}}
	w := &dirWatcher{ctx: context.Background(), f: f, notify: n.notify, changes: map[change]struct{}{}}
	t.Cleanup(w.close)
	return w, n
}

// Changes made while the watches are being added must be reported too
func TestChangeNotifyStarting(t *testing.T) {
	f := newChangeNotifyFs(t)
	write := func(remote string) {
		require.NoError(t, os.WriteFile(filepath.Join(f.root, remote), []byte("hello"), 0o666))
	}
	for _, dir := range []string{"old/sub", "rewritten", "new", "removed/gone"} {
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, dir), 0o777))
	}
	write("old/file")
	write("rewritten/file")
	time.Sleep(50 * time.Millisecond) // for the time to change on disk
	started := time.Now()
	time.Sleep(50 * time.Millisecond)
	write("rewritten/file")
	write("new/file")
	require.NoError(t, os.Remove(filepath.Join(f.root, "removed/gone")))

	w, n := newDirWatcher(t, f)
	require.NoError(t, w.open())
	w.started = started.Add(2 * time.Second) // it allows for times being 2 seconds out
	w.watch(nil, "", false)
	w.report()
	assert.Len(t, w.dirs, 6)
	assert.Equal(t, map[change]struct{}{
		{"rewritten/file", rfs.EntryObject}: {},
		{"new", rfs.EntryDirectory}:         {},
		{"new/file", rfs.EntryObject}:       {},
		{"removed", rfs.EntryDirectory}:     {},
	}, n.take())
}

// A directory may be found where it was moved to before the event for
// where it was moved from is handled.
func TestChangeNotifyFoundElsewhere(t *testing.T) {
	f := newChangeNotifyFs(t)
	require.NoError(t, os.MkdirAll(filepath.Join(f.root, "a/sub"), 0o777))
	w, _ := newDirWatcher(t, f)
	w.watchRoot(false)
	wd := w.root.children["a"].wd

	require.NoError(t, os.Rename(filepath.Join(f.root, "a"), filepath.Join(f.root, "b")))
	w.look(w.root, "b")
	assert.Len(t, w.dirs, 3)
	assert.Equal(t, "b", w.dirs[wd].remote(f))
	assert.NotContains(t, w.root.children, "a")
	assert.Contains(t, w.dirs[wd].children, "sub")
}

// If the kernel drops events then anything could have changed
func TestChangeNotifyOverflow(t *testing.T) {
	f := newChangeNotifyFs(t)
	require.NoError(t, os.MkdirAll(filepath.Join(f.root, "a/b"), 0o777))
	w, n := newDirWatcher(t, f)
	w.watchRoot(false)
	require.Len(t, w.dirs, 3)
	w.report()
	n.take()

	require.NoError(t, os.MkdirAll(filepath.Join(f.root, "a/missed"), 0o777))
	w.handleEvent(-1, unix.IN_Q_OVERFLOW, "")
	w.poll()
	assert.Len(t, w.dirs, 4)
	assert.Equal(t, map[change]struct{}{
		{"", rfs.EntryDirectory}:         {},
		{"a", rfs.EntryDirectory}:        {},
		{"a/b", rfs.EntryDirectory}:      {},
		{"a/missed", rfs.EntryDirectory}: {},
	}, n.take())
}

// Files may be put in a new directory before it can be watched
func TestChangeNotifyNewDirectory(t *testing.T) {
	f := newChangeNotifyFs(t)
	w, n := newDirWatcher(t, f)
	w.watchRoot(false)
	w.report()
	n.take()

	require.NoError(t, os.Mkdir(filepath.Join(f.root, "new"), 0o777))
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "new", "file"), nil, 0o666))
	w.look(w.root, "new")
	w.report()
	assert.Equal(t, map[change]struct{}{
		{"new", rfs.EntryDirectory}:   {},
		{"new/file", rfs.EntryObject}: {},
	}, n.take())
}

// The kernel queues an event for each watch which is removed, so
// removing a lot of them must not fill the queue.
func TestChangeNotifyRemovingWatches(t *testing.T) {
	const dirs = 3 * maxRemoveWatches
	f := newChangeNotifyFs(t)
	for i := range dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, "a", fmt.Sprint(i)), 0o777))
	}
	w, _ := newDirWatcher(t, f)
	w.watchRoot(false)
	require.Len(t, w.dirs, dirs+2)

	// handles the events until there are no more, returning how many
	// watches were removed and the most which were at once
	handle := func() (removed, most int) {
		for {
			select {
			case buf := <-w.events:
				n := 0
				for b := buf; len(b) > 0; b = b[unix.SizeofInotifyEvent+binary.NativeEndian.Uint32(b[12:]):] {
					if binary.NativeEndian.Uint32(b[4:])&unix.IN_IGNORED != 0 {
						n++
					}
				}
				removed += n
				most = max(most, n)
				w.handle(buf)
			case <-time.After(200 * time.Millisecond):
				return removed, most
			}
		}
	}

	require.NoError(t, os.Rename(filepath.Join(f.root, "a"), filepath.Join(f.root, "b")))
	removed, _ := handle()
	assert.Zero(t, removed, "renamed")
	assert.Len(t, w.dirs, dirs+2)

	w.handleEvent(-1, unix.IN_Q_OVERFLOW, "")
	w.poll()
	removed, _ = handle()
	assert.Zero(t, removed, "started again")
	assert.Len(t, w.dirs, dirs+2)

	require.NoError(t, os.Rename(filepath.Join(f.root, "b"), filepath.Join(t.TempDir(), "b")))
	removed, most := handle()
	assert.Equal(t, dirs+1, removed, "moved out")
	assert.LessOrEqual(t, most, 2*maxRemoveWatches)
	assert.Len(t, w.dirs, 1)
	assert.Empty(t, w.unused)
}

// Symlinks are listed with a suffix with --links
func TestChangeNotifyLinks(t *testing.T) {
	f := newChangeNotifyFs(t)
	f.opt.TranslateSymlinks = true
	n, _ := startChangeNotify(t, f)
	link := filepath.Join(f.root, "link")
	require.NoError(t, os.Symlink("somewhere", link))
	n.waitFor(t, "link"+rfs.LinkSuffix, rfs.EntryObject)
	n.take()
	require.NoError(t, os.Remove(link))
	n.waitFor(t, "link"+rfs.LinkSuffix, rfs.EntryObject)
}

func TestChangeNotifyRootSymlink(t *testing.T) {
	f := newChangeNotifyFs(t)
	require.NoError(t, os.Remove(f.root))
	require.NoError(t, os.Symlink(t.TempDir(), f.root))
	n, _ := startChangeNotify(t, f)

	// Point it somewhere else
	target := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(target, "dir"), 0o777))
	require.NoError(t, os.Symlink(target, f.root+".new"))
	require.NoError(t, os.Rename(f.root+".new", f.root))
	n.waitFor(t, "dir", rfs.EntryDirectory)
	require.NoError(t, os.WriteFile(filepath.Join(target, "dir", "file"), nil, 0o666))
	n.waitFor(t, "dir/file", rfs.EntryObject)
}

// listings returns a description of what is in each directory in root
func listings(t *testing.T, root string) map[string]string {
	out := map[string]string{"": ""}
	require.NoError(t, filepath.WalkDir(root, func(osPath string, d fs.DirEntry, err error) error {
		if err != nil || osPath == root {
			return err
		}
		remote, err := filepath.Rel(root, osPath)
		if err != nil {
			return err
		}
		entry := d.Name() + "/"
		if d.IsDir() {
			out[remote] += ""
		} else {
			info, err := d.Info()
			if err != nil {
				return err
			}
			entry = fmt.Sprintf("%s %d %v", d.Name(), info.Size(), info.ModTime())
		}
		out[parentOf(remote)] += entry + "\n"
		return nil
	}))
	return out
}

func parentOf(remote string) string {
	return strings.TrimPrefix(path.Dir(remote), ".")
}

// Make lots of changes, then check that every directory whose listing
// is different was reported, as the VFS relies on.
func TestChangeNotifyRandom(t *testing.T) {
	f := newChangeNotifyFs(t)
	outside := t.TempDir()
	n, _ := startChangeNotify(t, f)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewSource(seed))
	// Few enough names that they are often in use already
	randomPath := func() string {
		osPath := f.root
		for range 1 + r.Intn(4) {
			osPath = filepath.Join(osPath, string(rune('a'+r.Intn(4))))
		}
		return osPath
	}
	before := listings(t, f.root)
	for round := range 50 {
		for i := range 1 + r.Intn(100) {
			// Most of these fail some of the time which doesn't matter
			osPath := randomPath()
			switch r.Intn(8) {
			case 0, 1:
				_ = os.MkdirAll(osPath, 0o777)
			case 2, 3:
				_ = os.WriteFile(osPath, fmt.Append(nil, round, i), 0o666)
			case 4, 5:
				_ = os.Rename(osPath, randomPath())
			case 6:
				_ = os.RemoveAll(osPath)
			case 7:
				// Swap a directory with one outside
				tmp := filepath.Join(outside, "tmp")
				if os.Rename(osPath, tmp) == nil {
					_ = os.Rename(filepath.Join(outside, "spare"), osPath)
					_ = os.Rename(tmp, filepath.Join(outside, "spare"))
					_ = os.RemoveAll(tmp)
				}
			}
		}
		// Everything before these is reported by the time the second is,
		// as it can't be in the same report as the first
		for i := range 2 {
			last := fmt.Sprintf("last%d.%d", round, i)
			require.NoError(t, os.WriteFile(filepath.Join(f.root, last), nil, 0o666))
			n.waitFor(t, last, rfs.EntryObject)
		}

		invalid := map[string]bool{}
		for c := range n.take() {
			invalid[parentOf(c.remote)] = true
			if c.entryType == rfs.EntryDirectory {
				invalid[c.remote] = true
			}
		}
		after := listings(t, f.root)
		for remote, listing := range after {
			if old, found := before[remote]; found && old != listing {
				require.True(t, invalid[remote], "round %d: %q changed from:\n%sto:\n%s", round, remote, old, listing)
			}
		}
		before = after
	}
}
