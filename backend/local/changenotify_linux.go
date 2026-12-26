//go:build linux

package local

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/fs"
	"golang.org/x/sys/unix"
)

// watchMask is what is asked for on every watched directory.
//
// A file being written to is reported when it is closed as IN_MODIFY
// gives an event for every write.
const watchMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW

const (
	// maxPendingChanges is how many changes to save up before
	// reporting them without waiting for the poll interval.
	maxPendingChanges = 100_000

	// maxRemoveWatches is how many watches to remove at once. The
	// kernel queues an event for each and drops events if there are
	// more than fs.inotify.max_queued_events, which is 16384 by default.
	maxRemoveWatches = 1000
)

// ChangeNotify calls the passed function with a path that has had changes.
//
// Changes are saved up and reported every poll interval.
//
// Close the poll interval channel to stop being notified.
func (f *Fs) ChangeNotify(ctx context.Context, notifyFunc func(string, fs.EntryType), pollIntervalChan <-chan time.Duration) {
	go func() {
		w := &dirWatcher{ctx: ctx, f: f, notify: notifyFunc, changes: make(map[change]struct{})}
		defer w.close()
		var tick <-chan time.Time // nil if not watching
		for {
			select {
			case pollInterval, ok := <-pollIntervalChan:
				if !ok {
					return
				}
				if pollInterval == 0 {
					tick = nil
					w.close()
					continue
				}
				if tick == nil {
					w.watchRoot(false)
					fs.Infof(f, "Watching %d directories for changes", len(w.dirs))
				}
				tick = time.Tick(pollInterval)
			case buf := <-w.events:
				w.handle(buf)
			case <-tick:
				w.poll()
			}
		}
	}()
}

// watchedDir is a directory being watched
type watchedDir struct {
	parent   *watchedDir // nil for the root
	name     string      // leaf name, unused for the root
	wd       int         // inotify watch descriptor
	children map[string]*watchedDir
}

// path returns the OS path of the directory
func (d *watchedDir) path(f *Fs) string {
	if d.parent == nil {
		return f.root
	}
	return filepath.Join(d.parent.path(f), d.name)
}

// remote returns the path of the directory as returned by List
func (d *watchedDir) remote(f *Fs) string {
	if d.parent == nil {
		return ""
	}
	return f.cleanRemote(d.parent.remote(f), d.name)
}

// change is something to call the notify function with
type change struct {
	remote    string
	entryType fs.EntryType
}

// dirWatcher watches every directory in an Fs with inotify, which can't
// watch a directory recursively.
//
// Directories may have been renamed or replaced since an event about
// one happened, so an event is only taken as a reason to look at what
// has that name now. There is an event after each change to a name, so
// the last look at it finds what is still there.
type dirWatcher struct {
	ctx     context.Context
	f       *Fs
	notify  func(string, fs.EntryType)
	changes map[change]struct{} // to be reported
	logged  bool                // set if not being able to watch everything has been logged

	// These are for the inotify instance in use
	cancel  context.CancelFunc // nil if there isn't one
	file    *os.File
	fd      int         // of file, as calling file.Fd() makes it blocking
	events  chan []byte // events read from file
	started time.Time
	root    *watchedDir // nil if the root isn't being watched
	dirs    map[int]*watchedDir
	unused  map[int]struct{} // watch descriptors not in dirs which need removing
}

// open starts a new inotify instance which isn't watching anything yet
func (w *dirWatcher) open() error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("failed to start inotify: %w", err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	w.cancel = cancel
	w.file = os.NewFile(uintptr(fd), "inotify")
	w.fd = fd
	w.events = make(chan []byte)
	w.started = time.Now()
	w.dirs = make(map[int]*watchedDir)
	w.unused = make(map[int]struct{})
	go readEvents(ctx, w.f, w.file, w.events)
	return nil
}

// close stops watching, which removes all the watches at once
func (w *dirWatcher) close() {
	if w.cancel == nil {
		return
	}
	w.cancel()
	_ = w.file.Close()
	w.cancel, w.events, w.root, w.dirs, w.unused = nil, nil, nil, nil, nil
}

// readEvents sends the events read from file to events until file is closed
func readEvents(ctx context.Context, f *Fs, file *os.File, events chan<- []byte) {
	buf := make([]byte, 64*1024)
	for {
		n, err := file.Read(buf)
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				fs.Errorf(f, "Failed to read changes: %v", err)
			}
			return
		}
		select {
		case events <- bytes.Clone(buf[:n]):
		case <-ctx.Done():
			return
		}
	}
}

// watchRoot watches the root and every directory below it with a new
// inotify instance.
func (w *dirWatcher) watchRoot(report bool) {
	w.close()
	if err := w.open(); err != nil {
		w.logOnce(err)
		return
	}
	w.watch(nil, "", report)
}

// logOnce logs the first error which stops everything being watched
func (w *dirWatcher) logOnce(err error) {
	if !w.logged {
		fs.Errorf(w.f, "Can't watch every directory for changes: %v", err)
		w.logged = true
	}
}

// poll reports the changes, after starting again if the root isn't the
// directory being watched any more or if some changes were missed.
func (w *dirWatcher) poll() {
	watching := false
	if w.root != nil {
		wd, err := w.addWatch(w.f.root)
		watching = err == nil && wd == w.root.wd
		if !watching {
			w.changed("", fs.EntryDirectory)
		}
	}
	if !watching {
		w.watchRoot(true)
	}
	w.removeUnused(maxRemoveWatches)
	w.report()
}

// watch watches the directory name in parent and every directory below it.
//
// It reports what has changed in them since the inotify instance was
// started, as there were no events for that. If report is set it reports
// every directory as changed.
func (w *dirWatcher) watch(parent *watchedDir, name string, report bool) {
	if w.ctx.Err() != nil {
		return
	}
	dir := &watchedDir{parent: parent, name: name, children: map[string]*watchedDir{}}
	osPath := dir.path(w.f)
	if w.f.opt.OneFileSystem && parent != nil {
		fi, err := os.Lstat(osPath)
		if err != nil || readDevice(fi, true) != w.f.dev {
			return
		}
	}
	wd, err := w.addWatch(osPath)
	for err == nil && w.dirs[wd] != nil {
		// This directory was moved here, unless it is still where it
		// was too as it is mounted in more than one place. It can only
		// be watched in one of them.
		old := w.dirs[wd]
		if old.contains(parent) {
			return
		}
		if oldWd, oldErr := w.addWatch(old.path(w.f)); oldErr == nil && oldWd == wd {
			return
		}
		w.forget(old)
		wd, err = w.addWatch(osPath)
	}
	if errors.Is(err, unix.ENOSPC) {
		w.logOnce(fmt.Errorf("limit reached after %d - raise it with \"sysctl fs.inotify.max_user_watches=<number>\"", len(w.dirs)))
		return
	}
	if err != nil {
		fs.Debugf(w.f, "Not watching %q for changes: %v", osPath, err)
		return
	}
	dir.wd = wd
	w.dirs[wd] = dir
	delete(w.unused, wd)
	if parent == nil {
		w.root = dir
	} else {
		parent.children[name] = dir
	}
	// Read the directory after adding the watch so that there is an
	// event for anything created in it after that.
	entries, err := os.ReadDir(osPath)
	if err != nil {
		fs.Debugf(w.f, "Failed to read %q to watch it for changes: %v", osPath, err)
	}
	remote := dir.remote(w.f)
	if report || w.changedRecently(os.Stat(osPath)) {
		w.changed(remote, fs.EntryDirectory)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			w.watch(dir, entry.Name(), report)
		} else if w.changedRecently(entry.Info()) {
			w.changedFile(w.f.cleanRemote(remote, entry.Name()))
		}
	}
}

// changedRecently returns whether what fi describes was changed since
// the inotify instance was started.
func (w *dirWatcher) changedRecently(fi os.FileInfo, err error) bool {
	// Times are only kept to 2 seconds on some file systems
	return err == nil && readTime(cTime, fi).After(w.started.Add(-2*time.Second))
}

// addWatch adds a watch for the directory at osPath returning its watch
// descriptor, which is the same one if it is already being watched.
func (w *dirWatcher) addWatch(osPath string) (wd int, err error) {
	mask := uint32(watchMask)
	if osPath == w.f.root {
		mask &^= unix.IN_DONT_FOLLOW
	}
	for {
		wd, err = unix.InotifyAddWatch(w.fd, osPath, mask)
		if !errors.Is(err, unix.ENOSPC) || !w.removeUnused(1) {
			break
		}
	}
	if err == nil && w.dirs[wd] == nil {
		w.unused[wd] = struct{}{}
	}
	return wd, err
}

// removeUnused removes up to n of the unused watches, returning whether
// it removed any.
func (w *dirWatcher) removeUnused(n int) (removed bool) {
	for wd := range w.unused {
		if n == 0 {
			break
		}
		delete(w.unused, wd)
		// This fails if the directory has been deleted
		if _, err := unix.InotifyRmWatch(w.fd, uint32(wd)); err == nil {
			removed = true
			n--
		}
	}
	return removed
}

// contains returns whether dir is d or is below it
func (d *watchedDir) contains(dir *watchedDir) bool {
	for ; dir != nil; dir = dir.parent {
		if dir == d {
			return true
		}
	}
	return false
}

// forget dir and every directory below it.
//
// Their watches are kept for now as they may only have been renamed.
func (w *dirWatcher) forget(dir *watchedDir) {
	for _, child := range dir.children {
		w.forget(child)
	}
	delete(w.dirs, dir.wd)
	w.unused[dir.wd] = struct{}{}
	if dir.parent == nil {
		w.root = nil
	} else {
		delete(dir.parent.children, dir.name)
	}
}

// look makes what is being watched match what name in parent is now
//
// This starts again even if the same directory is still there, as it may
// have been somewhere else when events about what is in it were handled.
func (w *dirWatcher) look(parent *watchedDir, name string) {
	if old := parent.children[name]; old != nil {
		w.forget(old)
	}
	w.watch(parent, name, true)
}

// handle deals with a buffer of events
func (w *dirWatcher) handle(buf []byte) {
	for len(buf) >= unix.SizeofInotifyEvent {
		// The fields are the watch descriptor, mask, cookie and length
		// of the name, which is padded with NULs.
		wd := int(int32(binary.NativeEndian.Uint32(buf)))
		mask := binary.NativeEndian.Uint32(buf[4:])
		end := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buf[12:]))
		name := string(bytes.TrimRight(buf[unix.SizeofInotifyEvent:end], "\x00"))
		buf = buf[end:]
		w.handleEvent(wd, mask, name)
	}
	// The events from these cause this to be called again for the rest
	w.removeUnused(maxRemoveWatches)
}

// handleEvent deals with a single event
func (w *dirWatcher) handleEvent(wd int, mask uint32, name string) {
	if mask&unix.IN_Q_OVERFLOW != 0 {
		// poll starts again
		fs.Infof(w.f, "Too many changes at once so some were missed - will look at every directory again")
		w.close()
		return
	}
	dir := w.dirs[wd]
	if dir == nil {
		return // no longer being watched
	}
	if name == "" {
		// This is about the directory itself. Its parent has events for
		// it too, except for when it is unmounted. poll checks the root.
		if mask&(unix.IN_UNMOUNT|unix.IN_IGNORED) != 0 && dir.parent != nil {
			w.look(dir.parent, dir.name)
		}
		return
	}
	remote := w.f.cleanRemote(dir.remote(w.f), name)
	if mask&unix.IN_ISDIR == 0 {
		w.changedFile(remote)
		return
	}
	// If the permissions change it may be possible to watch it now
	if mask&unix.IN_ATTRIB == 0 || dir.children[name] == nil {
		w.look(dir, name)
	}
	w.changed(remote, fs.EntryDirectory)
}

// changedFile saves a change to something which isn't a directory
func (w *dirWatcher) changedFile(remote string) {
	w.changed(remote, fs.EntryObject)
	if w.f.opt.TranslateSymlinks {
		// It may be, or have been, a symlink
		w.changed(remote+fs.LinkSuffix, fs.EntryObject)
	}
}

// changed saves a change to be reported
func (w *dirWatcher) changed(remote string, entryType fs.EntryType) {
	w.changes[change{remote, entryType}] = struct{}{}
	if len(w.changes) >= maxPendingChanges {
		w.report()
	}
}

// report calls the notify function with the changes saved so far
func (w *dirWatcher) report() {
	for c := range w.changes {
		w.notify(c.remote, c.entryType)
	}
	w.changes = make(map[change]struct{})
}

// Check the interfaces are satisfied
var _ fs.ChangeNotifier = &Fs{}
