package dosya

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/pool"
	"github.com/rclone/rclone/lib/rest"
)

// Downloading.
//
// A file is read from a signed URL of the storage. The server counts each of
// those as a download of the whole file, so all the requests of one download
// share it. See readAhead for how this is made quick.

const (
	// The storage doesn't answer a request for minutes now and then, but it
	// does if it is asked again.
	answerTimeout = 3 * time.Second

	linkKeep = 4 * time.Minute // how long to use a signed URL that doesn't say how long it is good for
)

var (
	// errChanged is returned if there is a new version of the file being read
	errChanged = fserrors.NoLowLevelRetryError(errors.New("can't copy - source file is being updated"))
	errClosed  = errors.New("file already closed")
)

// link is a signed storage URL of a file
type link struct {
	url     string
	expires time.Time
	used    bool // set once a download uses it, protected by readAhead.mu
}

// newLink returns the link for a signed URL that was asked for at that time
func newLink(signed string, asked time.Time) *link {
	keep := linkKeep
	if u, err := url.Parse(signed); err == nil {
		if seconds, err := strconv.Atoi(u.Query().Get("X-Amz-Expires")); err == nil {
			keep = time.Duration(seconds) * time.Second * 4 / 5
		}
	}
	return &link{url: signed, expires: asked.Add(keep)}
}

func (l *link) expired() bool {
	return time.Now().After(l.expires)
}

// sameVersion returns whether two links are to the same version of a file,
// each of which has its own path
func sameVersion(a, b *link) bool {
	aURL, aErr := url.Parse(a.url)
	bURL, bErr := url.Parse(b.url)
	return aErr == nil && bErr == nil && aURL.Host == bURL.Host && aURL.Path == bURL.Path
}

// getLink returns a link of the object other than old, getting a new one if it
// has none that is still good
func (o *Object) getLink(ctx context.Context, old *link) (*link, error) {
	key := o.file.ID
	if old != nil {
		key = old.url
	}
	return makeOnce(ctx, o.fs.signing, key, func(ctx context.Context) (*link, error) {
		mu := &o.fs.ahead.mu
		mu.Lock()
		l := o.link
		mu.Unlock()
		if l != nil && l != old && !l.expired() {
			return l, nil
		}
		l, err := o.fs.downloadURL(ctx, o.file.ID)
		if err == nil && (old == nil || sameVersion(old, l)) {
			mu.Lock()
			o.link, l.used = l, true
			mu.Unlock()
		}
		return l, err
	})
}

// get opens a file of size bytes from start up to end, trying only once if retry
// isn't set
func (f *Fs) get(ctx context.Context, l *link, size, start, end int64, options []fs.OpenOption, retry bool) (resp *http.Response, err error) {
	opts := rest.Opts{
		Method:  "GET",
		RootURL: l.url,
		Options: append([]fs.OpenOption{&fs.RangeOption{Start: start, End: end - 1}}, options...),
		// The URL has its own and the storage refuses to be sent both
		ExtraHeaders: map[string]string{"Authorization": ""},
	}
	client := f.storage
	err = f.storagePacer.Call(func() (bool, error) {
		resp, err = client.Call(ctx, &opts)
		client = f.rest // which waits for as long as --timeout
		again, err := shouldRetry(ctx, resp, err)
		return again && retry, err
	})
	if hasStatus(err, http.StatusRequestedRangeNotSatisfiable) {
		return nil, errChanged
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't download file: %w", err)
	}
	// Something on the way may take out the range if it is all of the file
	got, length := resp.Header.Get("Content-Range"), resp.ContentLength
	if got == fmt.Sprintf("bytes %d-%d/%d", start, end-1, size) || (got == "" && length == size && length == end-start) {
		return resp, nil
	}
	_ = resp.Body.Close()
	fs.Debugf(f, "Expected bytes %d-%d of %d from the storage, but got %d (%q)", start, end-1, size, length, got)
	return nil, errChanged
}

// reader reads a part of a file
type reader struct {
	a     *readAhead
	ctx   context.Context
	o     *Object
	size  int64     // of the file
	whole bool      // whether this is a download of its own
	start int64     // where it started to read
	began time.Time // when it did
	// Sent with each request, which rules out reading ahead
	options []fs.OpenOption

	// Protected by a.mu
	link   *link         // nil if there is none yet
	off    int64         // of the next byte to read
	end    int64         // where to stop
	body   io.ReadCloser // being read, nil if there is none
	cut    int64         // where to stop reading body
	pieces []*piece      // what comes after that
	deep   bool          // whether to read ahead
	closed bool
}

// newReader opens o from start up to end with options, whole if that is all of it
// and it was asked for that way
func (a *readAhead) newReader(ctx context.Context, o *Object, start, end int64, whole bool, options []fs.OpenOption) (io.ReadCloser, error) {
	r := &reader{
		a: a, ctx: ctx, o: o, size: o.file.SizeBytes, whole: whole, start: start, began: time.Now(), options: options,
		off: start, end: end, cut: end, deep: whole && len(options) == 0,
	}
	err := r.begin()
	if err == nil {
		err = r.next()
	}
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// begin finds what there is of the file already
func (r *reader) begin() error {
	a, o := r.a, r.o
	a.mu.Lock()
	defer a.mu.Unlock()
	a.measure(r.began)
	alone := true
	for _, other := range a.readers {
		if other.o == o {
			alone = false
			if !r.whole && len(r.options) == 0 && len(other.options) == 0 {
				other.deep, r.deep = true, true
			}
		}
	}
	a.readers = append(a.readers, r)
	var it *item
	if r.whole && r.deep {
		it = a.open(r.ctx, o)
	}
	switch {
	case it != nil:
		if it.start != nil {
			r.pieces, r.cut = append(r.pieces, it.start), r.start
		} else {
			a.mu.Unlock()
			select {
			case <-it.signed:
			case <-r.ctx.Done():
			}
			a.mu.Lock()
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		r.link = it.link
	case !r.whole || (o.link != nil && !o.link.used):
		r.link = o.link
	}
	if r.link != nil && r.link.expired() && r.start == 0 && len(r.pieces) == 0 && (r.whole || alone) {
		r.link = nil // it doesn't matter if the next one is to another version
	}
	if r.link != nil {
		o.link, r.link.used = r.link, true
	}
	a.pump()
	return nil
}

// renew gets a new link if there is none that is still good, or anyway if the
// one there is doesn't work
func (r *reader) renew(broken bool) error {
	a, o := r.a, r.o
	a.mu.Lock()
	old, other := r.link, r.link
	if old == nil && r.whole {
		other = o.link // that was for another download
	}
	a.mu.Unlock()
	if old != nil && !broken && !old.expired() {
		return nil
	}
	l, err := o.getLink(r.ctx, other)
	if err != nil {
		return err
	}
	if old != nil && !sameVersion(old, l) {
		return errChanged
	}
	a.mu.Lock()
	r.link, o.link, l.used = l, l, true
	a.mu.Unlock()
	return nil
}

// ahead returns where the next piece to read ahead starts, which is at the
// end if there is none. Call with a.mu held.
func (r *reader) ahead() int64 {
	if len(r.pieces) > 0 {
		return r.pieces[len(r.pieces)-1].end
	}
	// A request for all of the rest can be cut short if that is worth it
	if r.cut == r.end && r.end-r.off >= 2*r.a.pieceSize {
		return r.off + r.a.pieceSize
	}
	return r.cut
}

// soon returns whether it will have read as far as end within readAheadTime, and
// well before the link expires. If not then it gets all of the rest with one
// request in time, as another link is another download. Call with a.mu held.
func (r *reader) soon(end int64) bool {
	took := time.Since(r.began)
	if r.off == r.start || took < quickPiece {
		return true
	}
	left := float64(took) * float64(end-r.off) / float64(r.off-r.start)
	return left < float64(min(readAheadTime, time.Until(r.link.expires)/2))
}

// nextPiece has the next piece read if it is time for that, and returns whether
// it is. Call with a.mu held.
func (r *reader) nextPiece() bool {
	if len(r.pieces) == 0 || r.off < r.cut {
		return false
	}
	p := r.pieces[0]
	r.pieces = r.pieces[1:]
	r.body, r.cut = &pieceReader{a: r.a, ctx: r.ctx, p: p}, p.end
	r.a.pump()
	return true
}

// next gets the body to read next
func (r *reader) next() error {
	a := r.a
	a.mu.Lock()
	isPiece := r.nextPiece()
	a.mu.Unlock()
	if isPiece {
		return nil
	}

	for again := false; ; again = true {
		if err := r.renew(again); err != nil {
			return err
		}
		a.mu.Lock()
		if r.nextPiece() { // which there wasn't before
			a.mu.Unlock()
			return nil
		}
		if len(r.pieces) == 0 {
			// Only as far as the first piece, if there is going to be one
			if r.deep {
				r.cut = min(r.off+a.pieceSize, r.end)
				a.pump()
			}
			if len(r.pieces) == 0 {
				r.cut = r.end
			}
		}
		l, start, end := r.link, r.off, r.cut
		a.direct++
		a.mu.Unlock()

		resp, err := a.f.get(r.ctx, l, r.size, start, end, r.options, true)

		a.mu.Lock()
		if err == nil && r.closed {
			_ = resp.Body.Close()
			err = errClosed
		}
		if err == nil {
			r.body = &directReader{ReadCloser: resp.Body, a: a}
		} else {
			a.direct--
			a.pump()
		}
		a.mu.Unlock()
		if again || !hasStatus(err, http.StatusForbidden, http.StatusNotFound) {
			return err
		}
	}
}

// Read reads up to len(b) bytes into b
func (r *reader) Read(b []byte) (n int, err error) {
	a := r.a
	for len(b) > 0 {
		a.mu.Lock()
		body, left, atEnd, closed := r.body, r.cut-r.off, r.off >= r.end, r.closed
		a.mu.Unlock()
		if closed {
			return 0, errClosed
		}
		if atEnd {
			return 0, io.EOF
		}
		if body == nil {
			if err = r.next(); err != nil {
				return 0, err
			}
			continue
		}
		// Not more than a piece, as cut can get that close meanwhile
		n, err = body.Read(b[:min(int64(len(b)), left, a.pieceSize)])
		if err == io.EOF {
			err = nil
			if int64(n) < left {
				err = io.ErrUnexpectedEOF
			}
		}
		_, isPiece := body.(*pieceReader)
		a.mu.Lock()
		r.off += int64(n)
		a.read += int64(n)
		a.at = time.Now()
		finished := r.body == body && (r.off >= r.cut || (err != nil && isPiece))
		if finished {
			r.body = nil
		}
		a.mu.Unlock()
		if finished {
			_ = body.Close()
			if err != nil && r.ctx.Err() == nil {
				fs.Debugf(r.o, "Couldn't read ahead: %v", err)
				err = nil // get the rest of the piece directly
			}
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, nil
}

// Close closes the file
func (r *reader) Close() (err error) {
	a := r.a
	a.mu.Lock()
	body, pieces := r.body, r.pieces
	r.body, r.pieces, r.closed = nil, nil, true
	for _, p := range pieces {
		a.dropPiece(p)
	}
	if r.whole && r.link != nil && r.off == r.start {
		r.link.used = false // it will be opened again
	}
	a.readers = slices.DeleteFunc(a.readers, func(other *reader) bool { return other == r })
	a.pump()
	a.mu.Unlock()
	if body != nil {
		err = body.Close()
	}
	return err
}

// directReader is the body of a request for what is being read
type directReader struct {
	io.ReadCloser
	a *readAhead
}

// Close closes the body
func (d *directReader) Close() error {
	err := d.ReadCloser.Close()
	d.a.mu.Lock()
	defer d.a.mu.Unlock()
	d.a.direct--
	d.a.pump()
	return err
}

// piece is a part of a file being read ahead
type piece struct {
	end     int64 // offset in the file
	pages   int
	ctx     context.Context // done when data isn't being written to any more
	cancel  context.CancelFunc
	data    *pool.RW
	done    chan struct{} // closed when all of it is here or won't be
	err     error         // set by then
	written bool          // set if data isn't being written to any more
	dropped bool          // set if nobody is interested any more
}

// pieceReader reads a piece
type pieceReader struct {
	a   *readAhead
	ctx context.Context
	p   *piece
}

// Read reads up to len(b) bytes into b, waiting for some to get here
func (r *pieceReader) Read(b []byte) (n int, err error) {
	for {
		done := false
		select {
		case <-r.p.done:
			done = true
		default:
		}
		n, err = r.p.data.Read(b)
		if n > 0 {
			return n, nil
		}
		if err != nil && err != io.EOF {
			return 0, err
		}
		if done {
			if r.p.err != nil {
				return 0, r.p.err
			}
			return 0, io.EOF
		}
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}
		r.p.data.WaitWrite(r.p.ctx)
	}
}

// Close drops the piece
func (r *pieceReader) Close() error {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	r.a.dropPiece(r.p)
	r.a.pump()
	return nil
}
