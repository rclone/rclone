// Package cache implements the Fs cache
package cache

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"
	"weak"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/lib/cache"
)

var (
	once           sync.Once // creation
	c              *cache.Cache
	mu             sync.Mutex            // mutex to protect remap
	remap          = map[string]string{} // map user supplied names to canonical names - [fsString]canonicalName
	childParentMap = map[string]string{} // tracks a one-to-many relationship between parent dirs and their direct children files - [child]parent
)

// live holds the backends the cache has held, which may still be in
// use - [canonicalName]liveEntry. It is protected by mu.
var live = map[string]liveEntry{}

// liveEntry is a weak pointer to a backend the cache has held, so it
// can be found while it is still in use after it has gone from the
// cache.
type liveEntry struct {
	ptr weak.Pointer[byte]
	typ reflect.Type // the type ptr points to
	err error        // the error the backend was cached with
}

// liveKey identifies a liveEntry for removeLive
type liveKey struct {
	key string
	ptr weak.Pointer[byte]
}

// addLive notes that f is cached under key with err, so it can be
// found for as long as it is in use.
//
// A backend which isn't a pointer can't be found once it has gone
// from the cache.
func addLive(key string, f fs.Fs, err error) {
	v := reflect.ValueOf(f)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Type().Elem().Size() == 0 {
		return
	}
	ptr := (*byte)(v.UnsafePointer())
	entry := liveEntry{ptr: weak.Make(ptr), typ: v.Type().Elem(), err: err}
	mu.Lock()
	old, found := live[key]
	live[key] = entry
	mu.Unlock()
	if found && old.ptr == entry.ptr {
		return // it has a cleanup already
	}
	runtime.AddCleanup(ptr, removeLive, liveKey{key: key, ptr: entry.ptr})
}

// removeLive removes a garbage collected backend from live
func removeLive(k liveKey) {
	mu.Lock()
	defer mu.Unlock()
	if entry, found := live[k.key]; found && entry.ptr == k.ptr {
		delete(live, k.key)
	}
}

// getLive returns the backend cached under key if it is still in
// use, and the error it was cached with.
func getLive(key string) (f fs.Fs, ok bool, err error) {
	mu.Lock()
	entry, found := live[key]
	mu.Unlock()
	if !found {
		return nil, false, nil
	}
	ptr := entry.ptr.Value()
	if ptr == nil {
		return nil, false, nil
	}
	return reflect.NewAt(entry.typ, unsafe.Pointer(ptr)).Interface().(fs.Fs), true, entry.err
}

func init() {
	fs.AddReloadHook(reloadExpire)
}

// reloadExpire applies --fs-cache-expire-duration and
// --fs-cache-expire-interval
func reloadExpire(ci *fs.ConfigInfo) error {
	createOnFirstUse()
	c.SetExpireDuration(time.Duration(ci.FsCacheExpireDuration))
	c.SetExpireInterval(time.Duration(ci.FsCacheExpireInterval))
	return nil
}

// Create the cache just once
func createOnFirstUse() {
	once.Do(func() {
		ci := fs.GetConfig(context.Background())
		c = cache.New()
		c.SetExpireDuration(time.Duration(ci.FsCacheExpireDuration))
		c.SetExpireInterval(time.Duration(ci.FsCacheExpireInterval))
		// Backends aren't shut down when they leave the cache as
		// they may still be in use. Those still alive at exit are
		// shut down by fs.ShutdownAll.
	})
}

// Canonicalize looks up fsString in the mapping from user supplied
// names to canonical names and return the canonical form
func Canonicalize(fsString string) string {
	createOnFirstUse()
	mu.Lock()
	canonicalName, ok := remap[fsString]
	mu.Unlock()
	if !ok {
		return fsString
	}
	fs.Debugf(nil, "fs cache: switching user supplied name %q for canonical name %q", fsString, canonicalName)
	return canonicalName
}

// Put in a mapping from fsString => canonicalName if they are different
func addMapping(fsString, canonicalName string) {
	if canonicalName == fsString {
		return
	}
	mu.Lock()
	remap[fsString] = canonicalName
	mu.Unlock()
}

// addChild tracks known file (child) to directory (parent) relationships.
// Note that the canonicalName of a child will always equal that of its parent,
// but not everything with an equal canonicalName is a child.
// It could be an alias or overridden version of a directory.
func addChild(child, parent string) {
	if child == parent {
		return
	}
	mu.Lock()
	childParentMap[child] = parent
	mu.Unlock()
}

// returns true if name is definitely known to be a child (i.e. a file, not a dir).
// returns false if name is a dir or if we don't know.
func isChild(child string) bool {
	mu.Lock()
	_, found := childParentMap[child]
	mu.Unlock()
	return found
}

// ensures that we return fs.ErrorIsFile when necessary
func getError(fsString string, err error) error {
	if err != nil && err != fs.ErrorIsFile {
		return err
	}
	if isChild(fsString) {
		return fs.ErrorIsFile
	}
	return nil
}

// useLive returns true if a backend still in use may be returned after
// it has gone from the cache. Setting the expiry duration to 0 turns
// this off with the rest of the cache.
func useLive() bool {
	return fs.GetConfig(context.Background()).FsCacheExpireDuration > 0
}

// GetFn gets an fs.Fs named fsString either from the cache or creates
// it afresh with the create function
func GetFn(ctx context.Context, fsString string, create func(ctx context.Context, fsString string) (fs.Fs, error)) (f fs.Fs, err error) {
	createOnFirstUse()
	canonicalFsString := Canonicalize(fsString)
	created := false
	value, err := c.Get(canonicalFsString, func(canonicalFsString string) (f any, ok bool, err error) {
		// A backend which has gone from the cache but is still in
		// use is reused, so everything using a remote shares one
		if useLive() {
			if f, ok, err := getLive(canonicalFsString); ok {
				return f, true, err
			}
		}
		f, err = create(ctx, fsString) // always create the backend with the original non-canonicalised string
		ok = err == nil || err == fs.ErrorIsFile
		created = ok
		return f, ok, err
	})
	f, ok := value.(fs.Fs)
	if err != nil && err != fs.ErrorIsFile {
		if ok {
			return f, err // for possible future uses of PutErr
		}
		return nil, err
	}
	if created {
		// create may not have used fs.NewFs
		fs.ShutdownAtExit(f)
		// Check we stored the Fs at the canonical name
		canonicalName := fs.ConfigString(f)
		if canonicalName != canonicalFsString {
			if inUse, ok, _ := getLive(canonicalName); ok && useLive() {
				// use the backend for canonicalName still in use
				// rather than the one just made
				fs.Debugf(nil, "fs cache: using backend in use %q for %q", canonicalName, canonicalFsString)
				c.Delete(canonicalFsString)
				f = inUse
				Put(canonicalName, f)
				addMapping(canonicalFsString, canonicalName)
				if err != nil {
					addChild(fsString, canonicalName)
				}
			} else if err == nil { // it's a dir
				fs.Debugf(nil, "fs cache: renaming cache item %q to be canonical %q", canonicalFsString, canonicalName)
				value, found := c.Rename(canonicalFsString, canonicalName)
				if found {
					f = value.(fs.Fs)
				}
				addMapping(canonicalFsString, canonicalName)
				addLive(canonicalName, f, nil)
			} else { // it's a file
				// the fs we cache is always the file's parent, never the file,
				// but we use the childParentMap to return the correct error status based on the fsString passed in.
				fs.Debugf(nil, "fs cache: renaming child cache item %q to be canonical for parent %q", canonicalFsString, canonicalName)
				value, found := c.Rename(canonicalFsString, canonicalName) // rename the file entry to parent
				if found {
					f = value.(fs.Fs) // if parent already exists, use it
				}
				Put(canonicalName, f)                        // force err == nil for the cache
				addMapping(canonicalFsString, canonicalName) // note the fsString-canonicalName connection for future lookups
				addChild(fsString, canonicalName)            // note the file-directory connection for future lookups
			}
		} else {
			addLive(canonicalFsString, f, err)
		}
	}
	return f, getError(fsString, err) // ensure fs.ErrorIsFile is returned when necessary
}

// Pin f into the cache until Unpin is called
func Pin(f fs.Fs) {
	createOnFirstUse()
	c.Pin(fs.ConfigString(f))
}

// PinUntilFinalized pins f into the cache until x is garbage collected
//
// x must be a pointer, and f must not refer to x.
func PinUntilFinalized(f fs.Fs, x any) {
	Pin(f)
	// A cleanup runs even if x refers to itself, which a finalizer
	// doesn't, and backends usually do through their features
	ptr := reflect.ValueOf(x)
	if ptr.Kind() != reflect.Pointer {
		panic(fmt.Sprintf("PinUntilFinalized: %T is not a pointer", x))
	}
	runtime.AddCleanup((*byte)(ptr.UnsafePointer()), Unpin, f)
}

// Unpin f from the cache
func Unpin(f fs.Fs) {
	createOnFirstUse()
	c.Unpin(fs.ConfigString(f))
}

// To avoid circular dependencies these are filled in by fs/rc/jobs/job.go
var (
	// JobGetJobID for internal use only
	JobGetJobID func(context.Context) (int64, bool)
	// JobOnFinish for internal use only
	JobOnFinish func(int64, func()) (func(), error)
)

// Get gets an fs.Fs named fsString either from the cache or creates it afresh
func Get(ctx context.Context, fsString string) (f fs.Fs, err error) {
	// If we are making a long lived backend which lives longer
	// than this request, we want to disconnect it from the
	// current context and in particular any WithCancel contexts,
	// but we want to preserve the config embedded in the context.
	newCtx := context.Background()
	newCtx = fs.CopyConfig(newCtx, ctx)
	newCtx = filter.CopyConfig(newCtx, ctx)
	f, err = GetFn(newCtx, fsString, fs.NewFs)
	if f == nil || (err != nil && err != fs.ErrorIsFile) {
		return f, err
	}
	// If this is part of an rc job then pin the backend until it finishes
	if JobOnFinish != nil && JobGetJobID != nil {
		if jobID, ok := JobGetJobID(ctx); ok {
			// fs.Debugf(f, "Pin for job %d", jobID)
			Pin(f)
			_, _ = JobOnFinish(jobID, func() {
				// fs.Debugf(f, "Unpin for job %d", jobID)
				Unpin(f)
			})
		}
	}
	return f, err
}

// GetArr gets []fs.Fs from []fsStrings either from the cache or creates it afresh
func GetArr(ctx context.Context, fsStrings []string) (f []fs.Fs, err error) {
	var fArr []fs.Fs
	for _, fsString := range fsStrings {
		f1, err1 := GetFn(ctx, fsString, fs.NewFs)
		if err1 != nil {
			return fArr, err1
		}
		fArr = append(fArr, f1)
	}
	return fArr, nil
}

// PutErr puts an fs.Fs named fsString into the cache with err
func PutErr(fsString string, f fs.Fs, err error) {
	createOnFirstUse()
	canonicalName := fs.ConfigString(f)
	c.PutErr(canonicalName, f, err)
	addLive(canonicalName, f, err)
	addMapping(fsString, canonicalName)
	if err == fs.ErrorIsFile {
		addChild(fsString, canonicalName)
	}
}

// Put puts an fs.Fs named fsString into the cache
func Put(fsString string, f fs.Fs) {
	PutErr(fsString, f, nil)
}

// ClearConfig deletes all entries which were based on the config name passed in
//
// Returns number of entries deleted
func ClearConfig(name string) (deleted int) {
	createOnFirstUse()
	// Remotes with overridden config are cached as name{hash}:
	// and { isn't valid in a remote name so can't match another one
	for _, prefix := range []string{name + ":", name + "{"} {
		ClearMappingsPrefix(prefix)
		deleted += c.DeletePrefix(prefix)
		clearLivePrefix(prefix)
	}
	return deleted
}

// Clear removes everything from the cache
func Clear() {
	createOnFirstUse()
	c.Clear()
	ClearMappings()
	clearLivePrefix("")
}

// clearLivePrefix stops the backends with keys starting with prefix
// being found while they are still in use
func clearLivePrefix(prefix string) {
	mu.Lock()
	defer mu.Unlock()
	for key := range live {
		if strings.HasPrefix(key, prefix) {
			delete(live, key)
		}
	}
}

// Entries returns the number of entries in the cache
func Entries() int {
	createOnFirstUse()
	return c.Entries()
}

// ClearMappings removes everything from remap and childParentMap
func ClearMappings() {
	mu.Lock()
	defer mu.Unlock()
	remap = map[string]string{}
	childParentMap = map[string]string{}
}

// ClearMappingsPrefix deletes all mappings to parents with given prefix
//
// Returns number of entries deleted
func ClearMappingsPrefix(prefix string) (deleted int) {
	mu.Lock()
	do := func(mapping map[string]string) {
		for key, val := range mapping {
			if !strings.HasPrefix(val, prefix) {
				continue
			}
			delete(mapping, key)
			deleted++
		}
	}
	do(remap)
	do(childParentMap)
	mu.Unlock()
	return deleted
}

// EntriesWithPinCount returns the number of pinned and unpinned entries in the cache
//
// Each entry is counted only once, regardless of entry.pinCount
func EntriesWithPinCount() (pinned, unpinned int) {
	createOnFirstUse()
	return c.EntriesWithPinCount()
}
