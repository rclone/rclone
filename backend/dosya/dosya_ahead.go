package dosya

import (
	"cmp"
	"context"
	"io"
	"math"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/pool"
)

const (
	readAheadPage   = 64 * 1024       // size of the buffers
	readAheadPiece  = 8 * 1024 * 1024 // most to ask the storage for at once
	readAheadStart  = 2               // most of those for a file that isn't open yet, in one request
	readAheadPieces = 4               // most of those for each file being read
	readAheadListed = 100000          // most files to remember the order of
	readAheadTime   = time.Minute     // pieces that won't be read by then aren't needed yet
	readAheadKeep   = 2 * time.Minute // how long to keep files that weren't opened

	filesInOrder   = 4    // files to be opened in order before any are read ahead
	foldersInOrder = 2    // folders to be opened in order before files of the next ones are
	activeFiles    = 1000 // files opened elsewhere after which rclone is done with a folder
	overtaken      = 16   // folders opened after which one before them won't be
	orderWindow    = 16   // how far to look back for files that weren't opened, for each being read

	// How many files to get links for before they are opened. The first three
	// are for each request at once.
	linksAhead    = 12              // most of the files that will be opened next
	linksInFolder = 4               // most of those in the same folder
	linksUnused   = 4               // most that aren't opened yet or never were
	linksShare    = 8               // plus one for this many files that were opened
	linksTime     = 5 * time.Second // most that can be read in that time

	// The number of requests goes up while a piece takes less than quickPiece
	// and down when it takes more than slowPiece
	quickPiece = time.Second
	slowPiece  = 2 * time.Second

	requestCost = 256 * 1024      // a request takes about as long as reading that much
	paceTime    = 5 * time.Second // how long to measure how quickly files are read for

	signTimeout = time.Minute
	signPause   = time.Minute // when the server didn't sign many URLs at once
)

// readAhead reads what will be needed next into memory
//
// Most of the time a small file takes goes on waiting for the signed URL and
// then for the first byte, and a big one can't be faster than one connection to
// the storage. So this gets, while something else is being read:
//
//   - The files that come after the one being opened, in the order they were
//     listed. rclone goes through several folders at once, each to the end.
//   - The pieces of a file that come after the one being read, if the file is
//     read whole or in several places at once, as multi-thread copies do. A
//     single range is not read ahead, as on a mount that can stop anywhere.
//
// Each of those files counts as a download, so files are read ahead only while
// they are being opened in that order, and there is a limit to how many can be
// for nothing.
type readAhead struct {
	f         *Fs
	pacer     *fs.Pacer // for links, so that being refused some doesn't hold up others
	pool      *pool.Pool
	pieceSize int64
	requests  int  // most requests to the storage at once, 0 to not read ahead
	pages     int  // most memory to use, in pages of the pool
	anyCase   bool // whether files are opened in the order of their names in lower case

	mu      sync.Mutex // protects the below
	limit   int        // most requests to read ahead at once, for now
	ahead   int        // number of requests to read ahead
	direct  int        // number of requests for what is being read
	used    int        // pages in use
	held    int        // pages in use for files which aren't open yet
	readers []*reader  // files being read

	at    time.Time // when anything was opened or read last
	read  int64     // cost of what was read
	since time.Time // that time
	pace  float64   // cost of what is read in a second, 0 if that isn't known

	folders map[string]*folder // those with files to be opened, by path
	order   []*folder          // the same in the order rclone gets to them, nil for those it is done with
	gone    int                // number of folders taken off the start of order
	active  []*folder          // those it is going through
	listed  int                // number of files in folders

	opened    int      // number of files opened
	inOrder   int      // those since any were passed over
	walk      sequence // of the folders in order, counted from the first one ever
	dirsInRow int      // folders opened since any were passed over

	pause   time.Time        // don't get links for files until then
	items   map[string]*item // files not opened yet which there is or will be a link for, by ID
	queue   []*item          // those to ask the storage for, in the order they will be opened
	round   int              // number of times that was worked out
	charged int              // number of files there was a link for that weren't opened
	tidying *time.Timer      // set while there are any items
}

// sequence is how far rclone has got with files or folders that it opens in
// order, give or take a few
type sequence struct {
	start int // the first one since any were passed over
	last  int // after the last one opened, 0 if none was
}

// open notes that number i is opened. waiting returns whether one before that
// wasn't yet, which is so for about as many as atOnce if they are in order.
//
// It returns 1 if they are, -1 if others were passed over, and 0 if that isn't
// clear.
func (s *sequence) open(i, atOnce int, waiting func(i int) bool) int {
	if i < s.last {
		return 0
	}
	from, n := max(s.start, i-atOnce*orderWindow), 0
	for j := from; j < i; j++ {
		if waiting(j) {
			n++
		}
	}
	s.last = i + 1
	switch {
	case n <= (i-from)/4:
		return 1
	case n <= atOnce:
		return 0
	}
	s.start = i
	return -1
}

// folder is the files of a folder in the order they will be opened
type folder struct {
	sequence
	path   string
	number int // in order, counted from the first one ever
	files  []listed
	left   int // number of files that weren't opened
	at     int // value of opened when the last one was
}

// listed is a file in a folder
type listed struct {
	key    string // which they are in order of
	file   version
	opened bool
}

// version is what is known of a file that tells one version from another
type version struct {
	id       string
	size     int64
	modified float64
}

func versionOf(o *Object) version {
	return version{id: o.file.ID, size: o.file.SizeBytes, modified: o.file.UpdatedAt}
}

func compareListed(a, b listed) int {
	return cmp.Or(strings.Compare(a.key, b.key), strings.Compare(a.file.id, b.file.id))
}

// item is a file that is read ahead
type item struct {
	version
	ctx    context.Context
	at     time.Time     // when it was planned to read it
	signed chan struct{} // closed when there is a link or won't be
	link   *link         // set by then, nil if there won't be
	start  *piece        // of the file, if that is in memory or on its way there
	round  int           // when it was last among the files to be opened next
	before int           // pages needed for those before it
}

func newReadAhead(ctx context.Context, f *Fs) *readAhead {
	ci := fs.GetConfig(ctx)
	a := &readAhead{
		f:         f,
		pacer:     newPacer(ctx),
		pieceSize: readAheadPiece,
		pages:     int(f.opt.ReadAhead / readAheadPage),
		folders:   map[string]*folder{},
		items:     map[string]*item{},
		// The local backend does it that way, and most files are copied there
		anyCase: ci.IgnoreCaseSync || runtime.GOOS == "windows" || runtime.GOOS == "darwin",
	}
	if ci.MaxBufferMemory > 0 {
		// Whoever waits for something that is read ahead has memory, and
		// that could wait for the memory
		a.pages = 0
	}
	a.pool = pool.New(pool.BufferCacheFlushTime, readAheadPage, a.pages, ci.UseMmap)
	if a.pages > 0 {
		a.requests = storageRequests(ctx)
		a.limit = 2 * ci.Transfers
	}
	return a
}

// storageRequests returns the most requests to the storage at once when
// reading ahead. One for a small file takes over 100ms, however small it is.
func storageRequests(ctx context.Context) int {
	ci := fs.GetConfig(ctx)
	return 4 * (ci.Checkers + ci.Transfers)
}

// measure measures how quickly files are read. Call it when one is opened, with
// mu held.
func (a *readAhead) measure(now time.Time) {
	switch took := now.Sub(a.since); {
	case len(a.readers) == 0 && now.Sub(a.at) > paceTime:
		a.since, a.read = now, 0 // nothing was going on
	case took > paceTime:
		a.pace = max(float64(a.read)/took.Seconds(), 1)
		a.since, a.read = now, 0
	}
	a.read += requestCost
	a.at = now
}

// pump asks for what comes next as far as there is room for it. Call with mu
// held.
func (a *readAhead) pump() {
	big := 0 // files being read that take a while
	for _, r := range a.readers {
		if r.end-r.off > a.pieceSize {
			big++
		}
	}
	for a.ahead < a.limit && a.ahead+a.direct < a.requests && (a.pumpPiece(big) || a.pumpFile(big)) {
	}
}

// pagesFor returns the pages needed for size bytes
func pagesFor(size int64) int {
	return int((size + readAheadPage - 1) / readAheadPage)
}

// pumpPiece asks for the next piece of the file being read that has the
// fewest, and returns whether it did. Call with mu held.
func (a *readAhead) pumpPiece(big int) bool {
	if big == 0 {
		return false
	}
	// With enough files being read there is no need for pieces
	pieces := min(a.requests/big-1, readAheadPieces)
	var next *reader
	for _, r := range a.readers {
		if r.deep && r.link != nil && !r.link.expired() && r.ahead() < r.end && len(r.pieces) < pieces &&
			(next == nil || len(r.pieces) < len(next.pieces)) && r.soon(min(r.ahead()+a.pieceSize, r.end)) {
			next = r
		}
	}
	if next == nil {
		return false
	}
	start := next.ahead()
	end := min(start+a.pieceSize, next.end)
	if a.used+pagesFor(end-start) > a.pages {
		return false
	}
	if len(next.pieces) == 0 {
		next.cut = start
	}
	next.pieces = append(next.pieces, a.start(next.ctx, next.link, next.size, start, end))
	return true
}

// pumpFile asks for the start of the next file to be opened, and returns
// whether it did. Call with mu held.
func (a *readAhead) pumpFile(big int) bool {
	for ; len(a.queue) > 0; a.queue = a.queue[1:] {
		it := a.queue[0]
		if a.items[it.id] != it || it.start != nil || it.link.expired() {
			continue
		}
		room := a.pages - (a.used - a.held)
		if big > 0 {
			room = min(room, a.pages/2) // leave some for the files being read
		}
		end := min(it.size, readAheadStart*a.pieceSize)
		pages := pagesFor(end)
		if it.before+pages > room || (a.held+pages > room && !a.evict()) {
			return false
		}
		it.start = a.start(it.ctx, it.link, it.size, 0, end)
		a.held += pages
		return true
	}
	return false
}

// evict frees the memory of the file that will be opened last, if ever, and
// returns whether there is some now. That isn't one there is room for, as those
// before it don't take up all of it. Call with mu held.
func (a *readAhead) evict() bool {
	var last *item
	for _, it := range a.items {
		if it.start != nil && (last == nil || it.round < last.round || (it.round == last.round && it.before > last.before)) {
			last = it
		}
	}
	if last == nil {
		return false
	}
	free := last.start.written
	a.unload(last)
	return free
}

// unload frees the memory of a file that wasn't opened yet. Call with mu held.
func (a *readAhead) unload(it *item) {
	if it.start != nil {
		a.held -= it.start.pages
		a.dropPiece(it.start)
		it.start = nil
	}
}

// start starts reading ahead a file of size bytes from start up to end. Call
// with mu held.
func (a *readAhead) start(ctx context.Context, l *link, size, start, end int64) *piece {
	p := &piece{end: end, pages: pagesFor(end - start), data: pool.NewRW(a.pool), done: make(chan struct{})}
	p.ctx, p.cancel = context.WithCancel(context.WithoutCancel(ctx))
	a.ahead++
	a.used += p.pages
	go func() {
		defer p.cancel()
		began := time.Now()
		p.err = a.fill(p.ctx, p.data, l, size, start, end)
		close(p.done)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.ahead--
		if !p.dropped {
			a.adapt(time.Since(began), p.err)
		}
		p.written = true
		if p.dropped {
			a.free(p)
		}
		a.pump()
	}()
	return p
}

// adapt adapts the number of requests at once to how the last one went. Call
// with mu held.
func (a *readAhead) adapt(took time.Duration, err error) {
	switch {
	case err != nil:
		a.limit = max(a.limit/2, 1)
	case took < quickPiece:
		a.limit = min(a.limit+1, a.requests)
	case took > slowPiece:
		a.limit = max(a.limit-1, 1)
	}
}

// fill reads a file of size bytes from start up to end into data. It doesn't
// retry anything, as that is left to the reader if it comes to this.
func (a *readAhead) fill(ctx context.Context, data *pool.RW, l *link, size, start, end int64) (err error) {
	resp, err := a.f.get(ctx, l, size, start, end, nil, false)
	if err != nil {
		return err
	}
	defer fs.CheckClose(resp.Body, &err)
	n, err := io.Copy(data, resp.Body)
	if err == nil && n != end-start {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// dropPiece frees the memory of p as soon as it isn't written to any more.
// Call with mu held.
func (a *readAhead) dropPiece(p *piece) {
	if p.dropped {
		return
	}
	p.dropped = true
	p.cancel()
	if p.written {
		a.free(p)
	}
}

// free frees the memory of p. Call with mu held.
func (a *readAhead) free(p *piece) {
	_ = p.data.Close()
	a.used -= p.pages
}

// key returns what files are sorted by
func (a *readAhead) key(name string) string {
	if a.anyCase {
		return strings.ToLower(name)
	}
	return name
}

// note notes the objects in the folder at dir, so that they can be read ahead
// when rclone gets to them
func (a *readAhead) note(ctx context.Context, dir string, objects []*Object) {
	if a.requests == 0 {
		return
	}
	ci, fi, useFilter := fs.GetConfig(ctx), filter.GetConfig(ctx), filter.GetUseFilter(ctx)
	d := &folder{path: dir, files: make([]listed, 0, len(objects))}
	for _, o := range objects {
		size := o.file.SizeBytes
		if size <= 0 || (ci.MultiThreadStreams > 1 && size >= int64(ci.MultiThreadCutoff)) || (useFilter && !fi.IncludeObject(ctx, o)) {
			continue
		}
		d.files = append(d.files, listed{key: a.key(path.Base(o.remote)), file: versionOf(o)})
	}
	slices.SortFunc(d.files, compareListed)

	a.mu.Lock()
	defer a.mu.Unlock()
	if old := a.folders[dir]; old != nil {
		a.forget(old)
	}
	if len(d.files) == 0 {
		return
	}
	d.left, d.number = len(d.files), a.gone+len(a.order)
	a.folders[dir] = d
	a.order = append(a.order, d)
	a.listed += len(d.files)
	for len(a.order) > 1 && (a.listed > readAheadListed || len(a.order) > readAheadListed) {
		a.shift()
	}
}

// shift takes the first folder off the order. Call with mu held.
func (a *readAhead) shift() {
	if d := a.order[0]; d != nil {
		a.forget(d)
	}
	a.order = a.order[1:]
	a.gone++
}

// forget forgets the files of d. Call with mu held.
func (a *readAhead) forget(d *folder) {
	a.listed -= len(d.files)
	delete(a.folders, d.path)
	a.order[d.number-a.gone] = nil
	a.active = slices.DeleteFunc(a.active, func(other *folder) bool { return other == d })
}

// find returns the folder of o and which of its files that is, or nil if it
// isn't one of those to be opened. Call with mu held.
func (a *readAhead) find(o *Object) (d *folder, i int) {
	dir, name := dircache.SplitPath(o.remote)
	d = a.folders[dir]
	if d == nil {
		return nil, 0
	}
	i, found := slices.BinarySearchFunc(d.files, listed{key: a.key(name), file: versionOf(o)}, compareListed)
	if !found || d.files[i].opened {
		return nil, 0
	}
	return d, i
}

// open notes that o is being opened whole, and works out what comes next. It
// returns the item for it if there is one. Call with mu held.
func (a *readAhead) open(ctx context.Context, o *Object) *item {
	it := a.items[o.file.ID]
	if it != nil {
		delete(a.items, it.id)
		a.charged--
		if it.version != versionOf(o) {
			a.unload(it)
			it = nil
		} else if it.start != nil {
			a.held -= it.start.pages
		}
	}
	d, i := a.find(o)
	if d == nil {
		return it
	}
	ci := fs.GetConfig(ctx)
	if d.last == 0 {
		a.openFolder(d, ci.Checkers, i <= ci.Transfers)
	} else if !slices.Contains(a.active, d) {
		a.active = append(a.active, d)
	}
	a.opened++
	d.at = a.opened
	switch d.open(i, ci.Transfers, func(i int) bool { return !d.files[i].opened }) {
	case 1:
		a.inOrder++
	case -1:
		a.inOrder = 0
	}
	a.done(d, i)
	a.plan(ctx, it == nil)
	return it
}

// openFolder notes that rclone gets to d, fromStart if that is at the first
// files of it. Call with mu held.
func (a *readAhead) openFolder(d *folder, checkers int, fromStart bool) {
	switch how := a.walk.open(d.number, checkers, func(i int) bool {
		i -= a.gone
		return i >= 0 && a.order[i] != nil && a.order[i].last == 0
	}); {
	case !fromStart || how < 0:
		a.dirsInRow = 0
	default:
		a.dirsInRow += how
	}
	a.active = slices.DeleteFunc(a.active, func(other *folder) bool { return a.opened-other.at > activeFiles })
	a.active = append(a.active, d)
	for len(a.order) > 0 && a.order[0] == nil && a.gone < a.walk.last-checkers*orderWindow {
		a.shift()
	}
}

// done notes that file i of d was opened. Call with mu held.
func (a *readAhead) done(d *folder, i int) {
	d.files[i].opened = true
	d.left--
	if d.left == 0 {
		a.forget(d)
	}
}

// coming calls yield with the files that will be opened next, in about that
// order, until it returns false. Call with mu held.
//
// rclone goes through some folders at once, though it may leave one for a while,
// and on to the next one when it is through with one of those.
func (a *readAhead) coming(yield func(d *folder, i int) bool) {
	type place struct {
		d          *folder
		i          int
		from, step int // about from + i * step files will be opened before that one
	}
	var places []place
	rest := math.MaxInt
	for _, d := range a.active {
		if d.last < len(d.files) && (d.start == 0 || d.last-d.start >= filesInOrder) {
			step := 1 + (a.opened-d.at)/4
			places = append(places, place{d: d, i: d.last, from: -d.last * step, step: step})
			rest = min(rest, (len(d.files)-d.last)*step)
		}
	}
	if len(places) == 0 {
		rest = 0
	}
	next := len(a.order)
	if a.dirsInRow >= foldersInOrder {
		next = min(max(max(a.walk.start, a.walk.last-overtaken)-a.gone, 0), next)
	}
	for {
		first, fewest := -1, 0
		for i, p := range places {
			if n := p.from + p.i*p.step; first < 0 || n < fewest {
				first, fewest = i, n
			}
		}
		if next < len(a.order) && (first < 0 || fewest >= rest) {
			if d := a.order[next]; d != nil && d.last == 0 {
				places = append(places, place{d: d, from: rest, step: 1})
				rest += len(d.files)
			}
			next++
			continue
		}
		if first < 0 {
			return
		}
		p := &places[first]
		if !p.d.files[p.i].opened && !yield(p.d, p.i) {
			return
		}
		p.i++
		if p.i == len(p.d.files) || p.i-p.d.last == linksInFolder*a.requests {
			places = slices.Delete(places, first, first+1)
		}
	}
}

// plan works out what to read ahead, and gets the links for it, many at once
// unless a file should have been read ahead and wasn't. Call with mu held.
func (a *readAhead) plan(ctx context.Context, missed bool) {
	a.queue = a.queue[:0]
	a.round++
	if a.requests == 0 || a.inOrder < filesInOrder {
		return
	}
	now := time.Now()
	files := min(a.inOrder, linksAhead*a.requests)
	left := linksUnused*a.requests + a.opened/linksShare - a.charged
	cost := 2 * int64(a.pages) * readAheadPage
	if a.pace > 0 {
		cost = min(cost, max(int64(a.pace*linksTime.Seconds()), readAheadPieces*a.pieceSize))
		if len(a.readers) >= fs.GetConfig(ctx).Transfers {
			// The time starts when the first of those being read is done
			first := int64(math.MaxInt64)
			for _, r := range a.readers {
				first = min(first, r.end-r.off)
			}
			cost -= first * int64(len(a.readers))
		}
	}
	ctx = context.WithoutCancel(ctx)
	var items []*item
	n, pages := 0, 0
	a.coming(func(d *folder, i int) bool {
		file := d.files[i].file
		n++
		if n > files || cost < 0 {
			return false
		}
		cost -= file.size + requestCost
		it := a.items[file.id]
		if it != nil && it.version != file {
			a.unload(it)
			delete(a.items, it.id)
			it = nil
		}
		if it == nil {
			if len(items) < min(left, downloadURLsMax) {
				items = append(items, &item{version: file, ctx: ctx, at: now, signed: make(chan struct{})})
			}
			return true
		}
		it.round, it.before = a.round, pages
		pages += pagesFor(min(file.size, readAheadStart*a.pieceSize))
		if it.start == nil && it.link != nil {
			a.queue = append(a.queue, it)
		}
		return true
	})
	if len(items) == 0 || (!missed && len(items) < min(n/6, downloadURLsMax)) || now.Before(a.pause) {
		return
	}
	for _, it := range items {
		a.items[it.id] = it
	}
	a.charged += len(items)
	a.tidyLater()
	go a.sign(ctx, items)
}

// sign gets the links of items
func (a *readAhead) sign(ctx context.Context, items []*item) {
	timeout, cancel := context.WithTimeout(ctx, signTimeout)
	defer cancel()
	fileIDs := make([]string, len(items))
	for i, it := range items {
		fileIDs[i] = it.id
	}
	links, err := a.f.downloadURLs(timeout, fileIDs)

	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		fs.Debugf(a.f, "Couldn't read ahead: %v", err)
		a.wait(signPause)
	}
	for _, it := range items {
		it.link = links[it.id]
		close(it.signed)
		if it.link == nil && a.items[it.id] == it {
			delete(a.items, it.id)
			a.charged--
		}
	}
	a.plan(ctx, false)
	a.pump()
}

// wait stops getting links for files that aren't open yet for some time. Call
// with mu held.
func (a *readAhead) wait(d time.Duration) {
	if until := time.Now().Add(d); until.After(a.pause) {
		a.pause = until
	}
}

// changed forgets what is known of o as it isn't the same any more
func (a *readAhead) changed(o *Object) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d, i := a.find(o); d != nil {
		a.done(d, i)
	}
	if it := a.items[o.file.ID]; it != nil {
		a.unload(it)
		delete(a.items, it.id)
	}
	o.link = nil
	a.pump()
}

// tidyLater has tidy called while there is something to tidy. Call with mu
// held.
func (a *readAhead) tidyLater() {
	if a.tidying == nil && len(a.items) > 0 {
		a.tidying = time.AfterFunc(readAheadKeep/2, a.tidy)
	}
}

// tidy frees the memory of files that weren't opened in time, and forgets the
// links that can't be used any more
func (a *readAhead) tidy() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tidying = nil
	for _, it := range a.items {
		if time.Since(it.at) >= readAheadKeep {
			a.unload(it)
		}
		if it.start == nil && it.link != nil && it.link.expired() {
			delete(a.items, it.id)
		}
	}
	if time.Since(a.at) >= readAheadKeep {
		a.inOrder, a.dirsInRow = 0, 0 // whatever is opened next is something else
	}
	a.pump()
	a.tidyLater()
}
