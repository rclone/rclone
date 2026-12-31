package dosya

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/operations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// randomString returns n bytes that aren't the same for two seeds
func randomString(seed int64, n int) string {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(seed)).Read(b)
	return string(b)
}

// fill makes files in folders and returns the objects for them in the order of
// their names
func (s *fakeServer) fill(f *Fs, folders, files, size int) (objects []*Object) {
	for i := range folders {
		dir := fmt.Sprintf("d%03d", i)
		for j := range files {
			s.write(fmt.Sprintf("%s/f%03d", dir, j), randomString(int64(i*files+j), size+j))
		}
		objects = append(objects, objectsIn(s.t, f, dir)...)
	}
	s.requests()
	return objects
}

// objectsIn lists a folder and returns the objects in it
func objectsIn(t testing.TB, f *Fs, dir string) (objects []*Object) {
	entries, err := f.List(context.Background(), dir)
	require.NoError(t, err)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Remote(), b.Remote()) })
	for _, entry := range entries {
		objects = append(objects, entry.(*Object))
	}
	return objects
}

// bigFile makes a file that is read ahead in pieces of 1000 bytes
func (s *fakeServer) bigFile(size int) (f *Fs, o *Object, content string) {
	content = randomString(1, size)
	s.write("big", content)
	f = s.mustFs("")
	f.ahead.pieceSize = 1000
	return f, objectsIn(s.t, f, "")[0], content
}

// readAll reads all of o, or what the options say
func readAll(o fs.Object, options ...fs.OpenOption) (string, error) {
	in, err := o.Open(context.Background(), options...)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(in)
	if closeErr := in.Close(); err == nil {
		err = closeErr
	}
	return string(b), err
}

// readInOrder reads objects in order, some at the same time as a copy does, and
// checks what is in them
func (s *fakeServer) readInOrder(objects []*Object, atOnce int) {
	contents := s.contents()
	var g errgroup.Group
	g.SetLimit(atOnce)
	for _, o := range objects {
		g.Go(func() error {
			got, err := operations.ReadFile(context.Background(), o)
			if err == nil && string(got) != contents[o.remote] {
				err = fmt.Errorf("%s isn't what it should be", o.remote)
			}
			return err
		})
	}
	require.NoError(s.t, g.Wait())
}

// links returns how many links there were in all, and the most for one file
func (s *fakeServer) links() (all, most int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.charged {
		all, most = all+n, max(most, n)
	}
	return all, most
}

// count returns how often route was asked for
func count(requests []string, route string) (n int) {
	for _, asked := range requests {
		if asked == route {
			n++
		}
	}
	return n
}

// settle waits until nothing is on its way to be read later
func settle(t testing.TB, f *Fs) {
	require.Eventually(t, func() bool {
		f.ahead.mu.Lock()
		defer f.ahead.mu.Unlock()
		for _, it := range f.ahead.items {
			select {
			case <-it.signed:
			default:
				return false
			}
		}
		return f.ahead.ahead == 0
	}, 10*time.Second, time.Millisecond)
}

// noneLeft checks that no memory is in use but for files that aren't open yet,
// and that nothing counts as being read
func noneLeft(t testing.TB, f *Fs) {
	require.Eventually(t, func() bool {
		f.ahead.mu.Lock()
		defer f.ahead.mu.Unlock()
		kept := 0
		for _, it := range f.ahead.items {
			if it.start != nil {
				kept += it.start.pages
			}
		}
		return f.ahead.used == kept && f.ahead.held == kept && f.ahead.ahead == 0 && f.ahead.direct == 0 && len(f.ahead.readers) == 0
	}, 10*time.Second, time.Millisecond)
}

// some returns whether this is one of every n calls
func some(n int32) func() bool {
	var calls atomic.Int32
	return func() bool { return calls.Add(1)%n == 0 }
}

// breaking breaks the connection after some bytes
type breaking struct {
	http.ResponseWriter
	left int
}

func (w *breaking) Write(b []byte) (int, error) {
	if len(b) > w.left {
		_, _ = w.ResponseWriter.Write(b[:w.left])
		w.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.left -= len(b)
	return w.ResponseWriter.Write(b)
}

func TestDownloadManyFiles(t *testing.T) {
	refuse := func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	for _, test := range []struct {
		name  string
		size  int
		pages int // of memory
		route string
		fail  fakeHook // some of the requests to route
	}{
		{name: "Small", size: 1, pages: 2048},
		{name: "Pieces", size: 3500, pages: 2048},
		{name: "LittleMemory", size: 3500, pages: 3},
		{name: "StorageFails", size: 1, pages: 2048, route: blobRoute, fail: refuse},
		{name: "LinksFail", size: 1, pages: 2048, route: linksRoute, fail: refuse},
		{name: "ConnectionsBreak", size: 3500, pages: 2048, route: blobRoute, fail: func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
			serve(&breaking{ResponseWriter: w, left: 500}, r)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFakeServer(t)
			f := s.mustFs("")
			f.ahead.pieceSize, f.ahead.pages = 1000, test.pages
			objects := s.fill(f, 10, 50, test.size)
			var now, most, pages atomic.Int32
			failing := some(5)
			for _, route := range []string{linksRoute, blobRoute} {
				s.hook(route, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
					if route == blobRoute {
						most.Store(max(most.Load(), now.Add(1)))
						defer now.Add(-1)
						f.ahead.mu.Lock()
						pages.Store(max(pages.Load(), int32(f.ahead.used)))
						f.ahead.mu.Unlock()
						time.Sleep(time.Millisecond)
					}
					if route == test.route && failing() {
						test.fail(w, r, serve)
					} else {
						serve(w, r)
					}
				})
			}
			s.readInOrder(objects, 4)
			noneLeft(t, f)
			assert.LessOrEqual(t, int(most.Load()), f.ahead.requests+4)
			assert.LessOrEqual(t, int(pages.Load()), test.pages)
			all, mostLinks := s.links()
			assert.Equal(t, len(objects), all)
			assert.Equal(t, 1, mostLinks)
			assert.Less(t, count(s.requests(), linkRoute), 100, "most are read ahead")
		})
	}
}

// Each link counts as a download, so there can't be many for files that don't
// get opened
func TestReadAheadWhatIsNext(t *testing.T) {
	for _, test := range []struct {
		name    string
		order   func(yield func(from, to int) bool) // of 10 folders with 100 files each
		atMost  int                                 // files read ahead for nothing
		atLeast int
	}{
		{"First", func(yield func(from, to int) bool) { yield(0, filesInOrder-1) }, 0, 0},
		{"Some", func(yield func(from, to int) bool) { yield(0, 20) }, 20, 5},
		{"Middle", func(yield func(from, to int) bool) { yield(50, 70) }, 20, 5},
		{"Folder", func(yield func(from, to int) bool) { yield(500, 600) }, 0, 0},
		{"Folders", func(yield func(from, to int) bool) { yield(0, 300) }, 192 + 300/8, 50},
		{"Scattered", func(yield func(from, to int) bool) {
			for i := 0; i < 1000 && yield(i, i+1); i += 7 {
			}
		}, 10, 0},
		{"Jump", func(yield func(from, to int) bool) { _ = yield(0, 100) && yield(640, 640+filesInOrder+1) }, filesInOrder + 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFakeServer(t)
			f := s.mustFs("")
			objects := s.fill(f, 10, 100, 1)
			opened := 0
			for from, to := range test.order {
				s.readInOrder(objects[from:to], 1)
				opened += to - from
			}
			settle(t, f)
			all, most := s.links()
			assert.LessOrEqual(t, all-opened, test.atMost)
			assert.GreaterOrEqual(t, all-opened, test.atLeast)
			assert.Equal(t, 1, most)
		})
	}
}

func TestReadAheadFilteredFiles(t *testing.T) {
	fi, err := filter.NewFilter(nil)
	require.NoError(t, err)
	require.NoError(t, fi.AddRule("- *[1-9]"))
	ctx := filter.SetUseFilter(filter.ReplaceConfig(context.Background(), fi), true)
	s := newFakeServer(t)
	f := s.mustFs("")
	s.fill(f, 1, 200, 1)
	entries, err := f.List(ctx, "d000")
	require.NoError(t, err)
	var objects []*Object
	for _, entry := range entries {
		if strings.HasSuffix(entry.Remote(), "0") {
			objects = append(objects, entry.(*Object))
		}
	}
	slices.SortFunc(objects, func(a, b *Object) int { return strings.Compare(a.remote, b.remote) })
	s.readInOrder(objects, 1)
	settle(t, f)
	all, _ := s.links()
	assert.Equal(t, 20, all)
	assert.Equal(t, filesInOrder, count(s.requests(), linkRoute), "all others are read ahead")
}

func TestReadAheadOff(t *testing.T) {
	ctx, ci := fs.AddConfig(context.Background())
	assert.NotZero(t, newReadAhead(ctx, &Fs{opt: Options{ReadAhead: fs.Mebi}}).requests)
	assert.Zero(t, newReadAhead(ctx, &Fs{}).requests)
	ci.MaxBufferMemory = fs.Gibi
	assert.Zero(t, newReadAhead(ctx, &Fs{opt: Options{ReadAhead: fs.Mebi}}).requests)
}

// The local backend has files in the order of their names in lower case on
// some systems
func TestReadAheadAnyCase(t *testing.T) {
	for _, anyCase := range []bool{false, true} {
		s := newFakeServer(t)
		f := s.mustFs("")
		f.ahead.anyCase = anyCase
		for i := range 60 {
			s.write(fmt.Sprintf("dir/%c%02d", "fFgG"[i%4], i), "x")
		}
		objects := objectsIn(t, f, "dir")
		if anyCase {
			slices.SortFunc(objects, func(a, b *Object) int {
				return strings.Compare(strings.ToLower(a.remote), strings.ToLower(b.remote))
			})
		}
		s.readInOrder(objects, 1)
		assert.Equal(t, filesInOrder, count(s.requests(), linkRoute), "all others are read ahead")
	}
}

func TestDownloadBigFile(t *testing.T) {
	for _, size := range []int{1, 999, 1000, 1001, 2001, 23456} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			s := newFakeServer(t)
			f, o, content := s.bigFile(size)
			// None is answered until there are as many as there should be
			want := int32(min((size+999)/1000, 1+readAheadPieces))
			var requests atomic.Int32
			enough := make(chan struct{})
			s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
				if requests.Add(1) == want {
					close(enough)
				}
				select {
				case <-enough:
				case <-time.After(5 * time.Second):
					t.Error("not enough requests at once")
				}
				serve(w, r)
			})
			got, err := readAll(o)
			require.NoError(t, err)
			assert.True(t, content == got)
			assert.Equal(t, int32((size+999)/1000), requests.Load())
			all, _ := s.links()
			assert.Equal(t, 1, all)
			noneLeft(t, f)
		})
	}
}

// A multi-thread copy is one download, whereas a mount can stop anywhere
func TestDownloadRanges(t *testing.T) {
	s := newFakeServer(t)
	f, o, content := s.bigFile(20000)
	got, err := readAll(o, &fs.RangeOption{Start: 5000, End: 14999})
	require.NoError(t, err)
	assert.True(t, content[5000:15000] == got)
	assert.Equal(t, 1, count(s.requests(), blobRoute))

	var g errgroup.Group
	for start := 0; start < len(content); start += 5000 {
		in, err := o.Open(context.Background(), &fs.RangeOption{Start: int64(start), End: int64(start) + 4999})
		require.NoError(t, err)
		g.Go(func() error {
			got, err := io.ReadAll(in)
			assert.True(t, content[start:start+5000] == string(got))
			assert.NoError(t, in.Close())
			return err
		})
	}
	require.NoError(t, g.Wait())
	assert.Greater(t, count(s.requests(), blobRoute), 4)

	got, err = readAll(o, &fs.HTTPOption{Key: "X-Test", Value: "is sent with each request"})
	require.NoError(t, err)
	assert.True(t, content == got)
	assert.Equal(t, 1, count(s.requests(), blobRoute))

	got, err = readAll(o, &fs.SeekOption{Offset: 20000})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, s.requests())
	all, _ := s.links()
	assert.Equal(t, 2, all, "one for the ranges and one for the whole file")
	noneLeft(t, f)
}

func TestDownloadFails(t *testing.T) {
	s := newFakeServer(t)
	f, o, content := s.bigFile(5000)
	s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		w.WriteHeader(http.StatusBadRequest)
	})
	_, err := readAll(o)
	require.Error(t, err)
	s.hook(blobRoute, nil)
	got, err := readAll(o)
	require.NoError(t, err)
	assert.True(t, content == got)
	all, _ := s.links()
	assert.Equal(t, 1, all, "the link wasn't used")

	// A piece that couldn't be read ahead is read when it is needed
	var once atomic.Bool
	s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=2000-") && !once.Swap(true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serve(w, r)
	})
	got, err = readAll(o)
	require.NoError(t, err)
	assert.True(t, content == got)
	assert.True(t, once.Load())
	noneLeft(t, f)
}

func TestDownloadStops(t *testing.T) {
	s := newFakeServer(t)
	f, o, content := s.bigFile(100000)
	for _, n := range []int{0, 1, 1000, 2500} {
		ctx, cancel := context.WithCancel(context.Background())
		in, err := o.Open(ctx)
		require.NoError(t, err)
		b := make([]byte, n)
		_, err = io.ReadFull(in, b)
		require.NoError(t, err)
		assert.Equal(t, content[:n], string(b))
		if n == 2500 {
			cancel()
			_, err = io.ReadAll(in)
			assert.ErrorIs(t, err, context.Canceled)
		}
		require.NoError(t, in.Close())
		cancel()
		noneLeft(t, f)
	}
}

func TestDownloadExpiredLink(t *testing.T) {
	s := newFakeServer(t)
	_, o, content := s.bigFile(20000)
	first := &fs.RangeOption{Start: 0, End: 9}
	_, err := readAll(o, first)
	require.NoError(t, err)
	s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		if r.URL.Query().Get("number") == "1" {
			w.WriteHeader(http.StatusForbidden)
		} else {
			serve(w, r)
		}
	})
	got, err := readAll(o, first)
	require.NoError(t, err)
	assert.Equal(t, content[:10], got)

	s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err = readAll(o, first)
	require.Error(t, err)
	all, _ := s.links()
	assert.Equal(t, 3, all, "only one new link each time")
}

// What is read has to be all of the same version
func TestDownloadChangedFile(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	f, o, content := s.bigFile(20000)
	in, err := o.Open(ctx, &fs.RangeOption{Start: 0, End: 9999})
	require.NoError(t, err)
	other := randomString(2, len(content))
	s.write("big", other)
	o.link.expires = time.Now().Add(-time.Second)
	_, err = readAll(o, &fs.RangeOption{Start: 10000, End: 19999})
	assert.ErrorIs(t, err, errChanged)
	require.NoError(t, in.Close())
	got, err := readAll(o)
	require.NoError(t, err)
	assert.True(t, other == got)

	s.write("big", content+"more")
	_, err = readAll(o)
	assert.ErrorIs(t, err, errChanged)
	s.hook(blobRoute, func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
		r.Header.Del("Range")
		serve(w, r)
	})
	_, err = readAll(o, &fs.RangeOption{Start: 10, End: 19})
	assert.ErrorIs(t, err, errChanged, "the range was ignored")
	noneLeft(t, f)
}

func TestReadAheadChangedFile(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t)
	f := s.mustFs("")
	objects := s.fill(f, 1, 60, 10)
	s.readInOrder(objects[:20], 1)
	settle(t, f)
	f.ahead.mu.Lock()
	for _, o := range objects[20:23] {
		require.NotNil(t, f.ahead.items[o.file.ID])
	}
	f.ahead.mu.Unlock()

	_, err := readAll(objects[0], &fs.RangeOption{Start: 0, End: 2})
	require.NoError(t, err)
	require.NoError(t, objects[0].Update(ctx, strings.NewReader("new"), upload("d000/f000", "new")))
	got, err := readAll(objects[0], &fs.RangeOption{Start: 0, End: 2})
	require.NoError(t, err)
	assert.Equal(t, "new", got)

	require.NoError(t, objects[20].Update(ctx, strings.NewReader("new"), upload("d000/f020", "new")))
	require.NoError(t, objects[21].Remove(ctx))
	_, err = readAll(objects[21])
	require.Error(t, err)
	s.write("d000/f022", "by another client").UpdatedAt++
	objects = objectsIn(t, f, "d000")
	s.readInOrder(objects[20:], 1)
	noneLeft(t, f)
}

// The server may not have the route for many links, or the API key not be
// allowed to use it. If there are only so many more downloads then they are for
// files that are open.
func TestReadAheadRefused(t *testing.T) {
	for _, test := range []struct {
		route  string
		status int
		most   int // requests for many links
	}{
		{linksRoute, http.StatusForbidden, 3}, // those that were on their way
		{linksRoute, http.StatusTooManyRequests, 3},
		{linkRoute, http.StatusTooManyRequests, 0},
	} {
		t.Run(fmt.Sprint(test.route, test.status), func(t *testing.T) {
			s := newFakeServer(t)
			f := s.mustFs("")
			objects := s.fill(f, 1, 100, 1)
			refuse := func(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
				w.WriteHeader(test.status)
			}
			if test.route == linkRoute {
				s.hookOnce(linkRoute, refuse)
			} else {
				s.hook(linksRoute, refuse)
			}
			s.readInOrder(objects[:50], 1)
			settle(t, f)
			requests := s.requests()
			assert.GreaterOrEqual(t, count(requests, linkRoute), 50)
			assert.LessOrEqual(t, count(requests, linksRoute), test.most)

			s.hook(linksRoute, nil)
			f.ahead.mu.Lock()
			assert.Greater(t, time.Until(f.ahead.pause), signPause/2)
			f.ahead.pause = time.Now()
			f.ahead.mu.Unlock()
			s.readInOrder(objects[50:], 1)
			assert.Less(t, count(s.requests(), linkRoute), 5)
			noneLeft(t, f)
		})
	}
}

func TestReadAheadTidiesUp(t *testing.T) {
	s := newFakeServer(t)
	f := s.mustFs("")
	s.readInOrder(s.fill(f, 1, 100, 1)[:20], 1)
	settle(t, f)
	f.ahead.tidy()
	f.ahead.mu.Lock()
	assert.NotZero(t, f.ahead.used, "they may still be opened")
	for _, it := range f.ahead.items {
		it.at = it.at.Add(-readAheadKeep)
	}
	f.ahead.mu.Unlock()
	f.ahead.tidy()
	f.ahead.mu.Lock()
	assert.Zero(t, f.ahead.used)
	assert.NotEmpty(t, f.ahead.items, "the links are still good")
	for _, it := range f.ahead.items {
		it.link.expires = time.Now().Add(-time.Second)
	}
	f.ahead.mu.Unlock()
	f.ahead.tidy()
	f.ahead.mu.Lock()
	defer f.ahead.mu.Unlock()
	assert.Empty(t, f.ahead.items)
}
