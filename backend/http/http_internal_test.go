package http

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	remoteName  = "TestHTTP"
	testPath    = "test"
	filesPath   = filepath.Join(testPath, "files")
	headers     = []string{"X-Potato", "sausage", "X-Rhubarb", "cucumber"}
	lineEndSize = 1
)

// prepareServer prepares the test server and shuts it down automatically
// when the test completes.
func prepareServer(t *testing.T) configmap.Simple {
	// file server for test/files
	fileServer := http.FileServer(http.Dir(filesPath))

	// verify the file path is correct, and also check which line endings
	// are used to get sizes right ("\n" except on Windows, but even there
	// we may have "\n" or "\r\n" depending on git crlf setting)
	fileList, err := os.ReadDir(filesPath)
	require.NoError(t, err)
	require.Greater(t, len(fileList), 0)
	for _, file := range fileList {
		if !file.IsDir() {
			data, _ := os.ReadFile(filepath.Join(filesPath, file.Name()))
			if strings.HasSuffix(string(data), "\r\n") {
				lineEndSize = 2
			}
			break
		}
	}

	// test the headers are there then pass on to fileServer
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := fmt.Sprintf("%s %s: Header ", r.Method, r.URL.Path)
		assert.Equal(t, headers[1], r.Header.Get(headers[0]), what+headers[0])
		assert.Equal(t, headers[3], r.Header.Get(headers[2]), what+headers[2])

		// Set the content disposition header for the fifth file
		// later we will check if it is set using the metadata method
		if r.URL.Path == "/five.txt.gz" {
			w.Header().Set("Content-Disposition", "attachment; filename=\"five.txt.gz\"")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Content-Language", "en-US")
			w.Header().Set("Content-Encoding", "gzip")
		}

		fileServer.ServeHTTP(w, r)
	})

	// Make the test server
	ts := httptest.NewServer(handler)

	// Configure the remote
	configfile.Install()
	// fs.Config.LogLevel = fs.LogLevelDebug
	// fs.Config.DumpHeaders = true
	// fs.Config.DumpBodies = true
	// config.FileSet(remoteName, "type", "http")
	// config.FileSet(remoteName, "url", ts.URL)

	m := configmap.Simple{
		"type":    "http",
		"url":     ts.URL,
		"headers": strings.Join(headers, ","),
	}
	t.Cleanup(ts.Close)

	return m
}

// prepare prepares the test server and shuts it down automatically
// when the test completes.
func prepare(t *testing.T) fs.Fs {
	m := prepareServer(t)

	// Instantiate it
	f, err := NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)

	return f
}

func testListRoot(t *testing.T, f fs.Fs, noSlash bool) {
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)

	sort.Sort(entries)

	require.Equal(t, 5, len(entries))

	e := entries[0]
	assert.Equal(t, "five.txt.gz", e.Remote())
	assert.Equal(t, int64(-1), e.Size())
	_, ok := e.(fs.Object)
	assert.True(t, ok)

	e = entries[1]
	assert.Equal(t, "four", e.Remote())
	assert.Equal(t, int64(-1), e.Size())
	_, ok = e.(fs.Directory)
	assert.True(t, ok)

	e = entries[2]
	assert.Equal(t, "one%.txt", e.Remote())
	assert.Equal(t, int64(5+lineEndSize), e.Size())
	_, ok = e.(*Object)
	assert.True(t, ok)

	e = entries[3]
	assert.Equal(t, "three", e.Remote())
	assert.Equal(t, int64(-1), e.Size())
	_, ok = e.(fs.Directory)
	assert.True(t, ok)

	e = entries[4]
	assert.Equal(t, "two.html", e.Remote())
	if noSlash {
		assert.Equal(t, int64(-1), e.Size())
		_, ok = e.(fs.Directory)
		assert.True(t, ok)
	} else {
		assert.Equal(t, int64(40+lineEndSize), e.Size())
		_, ok = e.(*Object)
		assert.True(t, ok)
	}
}

func TestListRoot(t *testing.T) {
	f := prepare(t)
	testListRoot(t, f, false)
}

func TestListRootNoSlash(t *testing.T) {
	f := prepare(t)
	f.(*Fs).opt.NoSlash = true

	testListRoot(t, f, true)
}

func TestListSubDir(t *testing.T) {
	f := prepare(t)

	entries, err := f.List(context.Background(), "three")
	require.NoError(t, err)

	sort.Sort(entries)

	assert.Equal(t, 1, len(entries))

	e := entries[0]
	assert.Equal(t, "three/underthree.txt", e.Remote())
	assert.Equal(t, int64(8+lineEndSize), e.Size())
	_, ok := e.(*Object)
	assert.True(t, ok)
}

func TestNewObject(t *testing.T) {
	f := prepare(t)

	o, err := f.NewObject(context.Background(), "four/under four.txt")
	require.NoError(t, err)

	assert.Equal(t, "four/under four.txt", o.Remote())
	assert.Equal(t, int64(8+lineEndSize), o.Size())
	_, ok := o.(*Object)
	assert.True(t, ok)

	// Test the time is correct on the object

	tObj := o.ModTime(context.Background())

	fi, err := os.Stat(filepath.Join(filesPath, "four", "under four.txt"))
	require.NoError(t, err)
	tFile := fi.ModTime()

	fstest.AssertTimeEqualWithPrecision(t, o.Remote(), tFile, tObj, time.Second)

	// check object not found
	o, err = f.NewObject(context.Background(), "not found.txt")
	assert.Nil(t, o)
	assert.Equal(t, fs.ErrorObjectNotFound, err)
}

func TestNewObjectWithLeadingSlash(t *testing.T) {
	f := prepare(t)

	o, err := f.NewObject(context.Background(), "/four/under four.txt")
	require.NoError(t, err)

	assert.Equal(t, "/four/under four.txt", o.Remote())
	assert.Equal(t, int64(8+lineEndSize), o.Size())
	_, ok := o.(*Object)
	assert.True(t, ok)

	// Test the time is correct on the object

	tObj := o.ModTime(context.Background())

	fi, err := os.Stat(filepath.Join(filesPath, "four", "under four.txt"))
	require.NoError(t, err)
	tFile := fi.ModTime()

	fstest.AssertTimeEqualWithPrecision(t, o.Remote(), tFile, tObj, time.Second)

	// check object not found
	o, err = f.NewObject(context.Background(), "/not found.txt")
	assert.Nil(t, o)
	assert.Equal(t, fs.ErrorObjectNotFound, err)
}

func TestNewObjectWithMetadata(t *testing.T) {
	f := prepare(t)
	o, err := f.NewObject(context.Background(), "/five.txt.gz")
	require.NoError(t, err)
	assert.Equal(t, "five.txt.gz", o.Remote())
	ho, ok := o.(*Object)
	assert.True(t, ok)
	metadata, err := ho.Metadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "text/plain; charset=utf-8", metadata["content-type"])
	assert.Equal(t, "attachment; filename=\"five.txt.gz\"", metadata["content-disposition"])
	assert.Equal(t, "five.txt.gz", metadata["content-disposition-filename"])
	assert.Equal(t, "no-cache", metadata["cache-control"])
	assert.Equal(t, "en-US", metadata["content-language"])
	assert.Equal(t, "gzip", metadata["content-encoding"])
}

func TestOpen(t *testing.T) {
	m := prepareServer(t)

	for _, head := range []bool{false, true} {
		if !head {
			m.Set("no_head", "true")
		}
		f, err := NewFs(context.Background(), remoteName, "", m)
		require.NoError(t, err)

		for _, rangeRead := range []bool{false, true} {
			o, err := f.NewObject(context.Background(), "four/under four.txt")
			require.NoError(t, err)

			if !head {
				// Test mod time is still indeterminate
				tObj := o.ModTime(context.Background())
				assert.Equal(t, time.Duration(0), time.Unix(0, 0).Sub(tObj))

				// Test file size is still indeterminate
				assert.Equal(t, int64(-1), o.Size())
			}

			var data []byte
			if !rangeRead {
				// Test normal read
				fd, err := o.Open(context.Background())
				require.NoError(t, err)
				data, err = io.ReadAll(fd)
				require.NoError(t, err)
				require.NoError(t, fd.Close())
				if lineEndSize == 2 {
					assert.Equal(t, "beetroot\r\n", string(data))
				} else {
					assert.Equal(t, "beetroot\n", string(data))
				}
			} else {
				// Test with range request
				fd, err := o.Open(context.Background(), &fs.RangeOption{Start: 1, End: 5})
				require.NoError(t, err)
				data, err = io.ReadAll(fd)
				require.NoError(t, err)
				require.NoError(t, fd.Close())
				assert.Equal(t, "eetro", string(data))
			}

			fi, err := os.Stat(filepath.Join(filesPath, "four", "under four.txt"))
			require.NoError(t, err)
			tFile := fi.ModTime()

			// Test the time is always correct on the object after file open
			tObj := o.ModTime(context.Background())
			fstest.AssertTimeEqualWithPrecision(t, o.Remote(), tFile, tObj, time.Second)

			if !rangeRead {
				// Test the file size
				assert.Equal(t, int64(len(data)), o.Size())
			}
		}
	}
}

func TestNoHeadMetadataDefaults(t *testing.T) {
	tests := []struct {
		name        string
		size        string
		modTime     string
		wantSize    int64
		wantModTime time.Time
	}{
		{
			name:        "defaults",
			wantSize:    -1,
			wantModTime: timeUnset,
		}, {
			name:        "zero size",
			size:        "0B",
			wantSize:    0,
			wantModTime: timeUnset,
		}, {
			name:        "configured metadata",
			size:        "100B",
			modTime:     "2024-08-05T07:36:07Z",
			wantSize:    100,
			wantModTime: time.Date(2024, 8, 5, 7, 36, 7, 0, time.UTC),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := prepareServer(t)
			m.Set("no_head", "true")
			if test.size != "" {
				m.Set("no_head_size", test.size)
			}
			if test.modTime != "" {
				m.Set("no_head_time", test.modTime)
			}

			f, err := NewFs(context.Background(), remoteName, "", m)
			require.NoError(t, err)
			o, err := f.NewObject(context.Background(), "four/under four.txt")
			require.NoError(t, err)

			assert.Equal(t, test.wantSize, o.Size())
			assert.Equal(t, test.wantModTime, o.ModTime(context.Background()))
		})
	}
}

func TestMimeType(t *testing.T) {
	f := prepare(t)

	o, err := f.NewObject(context.Background(), "four/under four.txt")
	require.NoError(t, err)

	do, ok := o.(fs.MimeTyper)
	require.True(t, ok)
	assert.Equal(t, "text/plain; charset=utf-8", do.MimeType(context.Background()))
}

func TestIsAFileRoot(t *testing.T) {
	m := prepareServer(t)

	f, err := NewFs(context.Background(), remoteName, "one%.txt", m)
	assert.Equal(t, err, fs.ErrorIsFile)

	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)

	require.Equal(t, 1, len(entries))

	e := entries[0]
	assert.Equal(t, "one%.txt", e.Remote())
	assert.Equal(t, int64(5+lineEndSize), e.Size())
	_, ok := e.(*Object)
	assert.True(t, ok)

	_, err = f.List(context.Background(), "anysub")
	assert.Equal(t, fs.ErrorDirNotFound, err)
}

func TestIsAFileSubDir(t *testing.T) {
	m := prepareServer(t)

	f, err := NewFs(context.Background(), remoteName, "three/underthree.txt", m)
	assert.Equal(t, err, fs.ErrorIsFile)

	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)

	sort.Sort(entries)

	assert.Equal(t, 1, len(entries))

	e := entries[0]
	assert.Equal(t, "underthree.txt", e.Remote())
	assert.Equal(t, int64(8+lineEndSize), e.Size())
	_, ok := e.(*Object)
	assert.True(t, ok)
}

func TestParseName(t *testing.T) {
	for i, test := range []struct {
		base    string
		val     string
		wantErr error
		want    string
	}{
		{"http://example.com/", "potato", nil, "potato"},
		{"http://example.com/dir/", "potato", nil, "potato"},
		{"http://example.com/dir/", "potato?download=true", errFoundQuestionMark, ""},
		{"http://example.com/dir/", "../dir/potato", nil, "potato"},
		{"http://example.com/dir/", "..", errNotUnderRoot, ""},
		{"http://example.com/dir/", "http://example.com/", errNotUnderRoot, ""},
		{"http://example.com/dir/", "http://example.com/dir/", errNameIsEmpty, ""},
		{"http://example.com/dir/", "http://example.com/dir/potato", nil, "potato"},
		{"http://example.com/dir/", "https://example.com/dir/potato", errSchemeMismatch, ""},
		{"http://example.com/dir/", "http://notexample.com/dir/potato", errHostMismatch, ""},
		{"http://example.com/dir/", "/dir/", errNameIsEmpty, ""},
		{"http://example.com/dir/", "/dir/potato", nil, "potato"},
		{"http://example.com/dir/", "subdir/potato", errNameContainsSlash, ""},
		{"http://example.com/dir/", "With percent %25.txt", nil, "With percent %.txt"},
		{"http://example.com/dir/", "With colon :", errURLJoinFailed, ""},
		{"http://example.com/dir/", rest.URLPathEscape("With colon :"), nil, "With colon :"},
		{"http://example.com/Dungeons%20%26%20Dragons/", "/Dungeons%20&%20Dragons/D%26D%20Basic%20%28Holmes%2C%20B%2C%20X%2C%20BECMI%29/", nil, "D&D Basic (Holmes, B, X, BECMI)/"},
	} {
		u, err := url.Parse(test.base)
		require.NoError(t, err)
		got, gotErr := parseName(u, test.val)
		what := fmt.Sprintf("test %d base=%q, val=%q", i, test.base, test.val)
		assert.Equal(t, test.wantErr, gotErr, what)
		assert.Equal(t, test.want, got, what)
	}
}

// Load HTML from the file given and parse it, checking it against the entries passed in
func parseHTML(t *testing.T, name string, base string, want []string) {
	in, err := os.Open(filepath.Join(testPath, "index_files", name))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, in.Close())
	}()
	if base == "" {
		base = "http://example.com/"
	}
	u, err := url.Parse(base)
	require.NoError(t, err)
	entries, err := parse(u, in)
	require.NoError(t, err)
	assert.Equal(t, want, entries)
}

func TestParseEmpty(t *testing.T) {
	parseHTML(t, "empty.html", "", []string(nil))
}

func TestParseApache(t *testing.T) {
	parseHTML(t, "apache.html", "http://example.com/nick/pub/", []string{
		"SWIG-embed.tar.gz",
		"avi2dvd.pl",
		"cambert.exe",
		"cambert.gz",
		"fedora_demo.gz",
		"gchq-challenge/",
		"mandelterm/",
		"pgp-key.txt",
		"pymath/",
		"rclone",
		"readdir.exe",
		"rush_hour_solver_cut_down.py",
		"snake-puzzle/",
		"stressdisk/",
		"timer-test",
		"words-to-regexp.pl",
		"Now 100% better.mp3",
		"Now better.mp3",
	})
}

func TestParseMemstore(t *testing.T) {
	parseHTML(t, "memstore.html", "", []string{
		"test/",
		"v1.35/",
		"v1.36-01-g503cd84/",
		"rclone-beta-latest-freebsd-386.zip",
		"rclone-beta-latest-freebsd-amd64.zip",
		"rclone-beta-latest-windows-amd64.zip",
	})
}

func TestParseNginx(t *testing.T) {
	parseHTML(t, "nginx.html", "", []string{
		"deltas/",
		"objects/",
		"refs/",
		"state/",
		"config",
		"summary",
	})
}

func TestParseCaddy(t *testing.T) {
	parseHTML(t, "caddy.html", "", []string{
		"mimetype.zip",
		"rclone-delete-empty-dirs.py",
		"rclone-show-empty-dirs.py",
		"stat-windows-386.zip",
		"v1.36-155-gcf29ee8b-team-driveβ/",
		"v1.36-156-gca76b3fb-team-driveβ/",
		"v1.36-156-ge1f0e0f5-team-driveβ/",
		"v1.36-22-g06ea13a-ssh-agentβ/",
	})
}

func TestFsNoSlashRoots(t *testing.T) {
	// Test Fs with roots that does not end with '/', the logic that
	// decides if url is to be considered a file or directory, based
	// on result from a HEAD request.

	// Handler for faking HEAD responses with different status codes
	headCount := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			headCount++
			responseCode, err := strconv.Atoi(path.Base(r.URL.String()))
			require.NoError(t, err)
			if strings.HasPrefix(r.URL.String(), "/redirect/") {
				var redir string
				if strings.HasPrefix(r.URL.String(), "/redirect/file/") {
					redir = "/redirected"
				} else if strings.HasPrefix(r.URL.String(), "/redirect/dir/") {
					redir = "/redirected/"
				} else {
					require.Fail(t, "Redirect test requests must start with '/redirect/file/' or '/redirect/dir/'")
				}
				http.Redirect(w, r, redir, responseCode)
			} else {
				http.Error(w, http.StatusText(responseCode), responseCode)
			}
		}
	})

	// Make the test server
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// Configure the remote
	configfile.Install()
	m := configmap.Simple{
		"type": "http",
		"url":  ts.URL,
	}

	// Test
	for i, test := range []struct {
		root   string
		isFile bool
	}{
		// 2xx success
		{"parent/200", true},
		{"parent/204", true},

		// 3xx redirection Redirect status 301, 302, 303, 307, 308
		{"redirect/file/301", true}, // Request is redirected to "/redirected"
		{"redirect/dir/301", false}, // Request is redirected to "/redirected/"
		{"redirect/file/302", true}, // Request is redirected to "/redirected"
		{"redirect/dir/302", false}, // Request is redirected to "/redirected/"
		{"redirect/file/303", true}, // Request is redirected to "/redirected"
		{"redirect/dir/303", false}, // Request is redirected to "/redirected/"

		{"redirect/file/304", true}, // Not really a redirect, handled like 4xx errors (below)
		{"redirect/file/305", true}, // Not really a redirect, handled like 4xx errors (below)
		{"redirect/file/306", true}, // Not really a redirect, handled like 4xx errors (below)

		{"redirect/file/307", true}, // Request is redirected to "/redirected"
		{"redirect/dir/307", false}, // Request is redirected to "/redirected/"
		{"redirect/file/308", true}, // Request is redirected to "/redirected"
		{"redirect/dir/308", false}, // Request is redirected to "/redirected/"

		// 4xx client errors
		{"parent/403", true},  // Forbidden status (head request blocked)
		{"parent/404", false}, // Not found status
	} {
		for _, noHead := range []bool{false, true} {
			var isFile bool
			if noHead {
				m.Set("no_head", "true")
				isFile = true
			} else {
				m.Set("no_head", "false")
				isFile = test.isFile
			}
			headCount = 0
			f, err := NewFs(context.Background(), remoteName, test.root, m)
			if noHead {
				assert.Equal(t, 0, headCount)
			} else {
				assert.Equal(t, 1, headCount)
			}
			if isFile {
				assert.ErrorIs(t, err, fs.ErrorIsFile)
			} else {
				assert.NoError(t, err)
			}
			var endpoint string
			if isFile {
				parent, _ := path.Split(test.root)
				endpoint = "/" + parent
			} else {
				endpoint = "/" + test.root + "/"
			}
			what := fmt.Sprintf("i=%d, root=%q, isFile=%v, noHead=%v", i, test.root, isFile, noHead)
			assert.Equal(t, ts.URL+endpoint, f.String(), what)
		}
	}
}

// readRedirected makes an http remote with the configured headers
// pointing at url and reads file.txt from it, checking the content
func readRedirected(t *testing.T, url string) {
	configfile.Install()
	m := configmap.Simple{
		"type":    "http",
		"url":     url + "/",
		"headers": strings.Join(headers, ","),
	}
	f, err := NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)

	o, err := f.NewObject(context.Background(), "file.txt")
	require.NoError(t, err)
	fd, err := o.Open(context.Background())
	require.NoError(t, err)
	data, err := io.ReadAll(fd)
	require.NoError(t, err)
	require.NoError(t, fd.Close())
	assert.Equal(t, "hello", string(data))
}

func TestRedirectKeepsHeadersOnSameHost(t *testing.T) {
	var got http.Header
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moved/") {
			http.Redirect(w, r, ts.URL+"/moved"+r.URL.Path, http.StatusFound)
			return
		}
		got = r.Header.Clone()
		_, _ = w.Write([]byte("hello"))
	}))
	defer ts.Close()

	readRedirected(t, ts.URL)

	require.NotNil(t, got)
	for i := 0; i < len(headers); i += 2 {
		assert.Equal(t, headers[i+1], got.Get(headers[i]))
	}
}

func TestRedirectRefusesHTTPSDowngrade(t *testing.T) {
	// A plaintext server to be redirected to
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer target.Close()

	// An HTTPS server which redirects to plaintext HTTP
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer ts.Close()

	// open makes a remote pointing at ts with or without headers
	// and opens file.txt on it
	open := func(t *testing.T, withHeaders, allowDowngrade bool) (io.ReadCloser, error) {
		configfile.Install()
		m := configmap.Simple{
			"type":    "http",
			"url":     ts.URL + "/",
			"no_head": "true",
		}
		if withHeaders {
			m.Set("headers", strings.Join(headers, ","))
		}
		ctx, ci := fs.AddConfig(context.Background())
		ci.InsecureSkipVerify = true
		ci.AllowHTTPSDowngrade = allowDowngrade
		f, err := NewFs(ctx, remoteName, "", m)
		require.NoError(t, err)

		// no_head means NewObject doesn't make a request so use Open to make one
		o, err := f.NewObject(ctx, "file.txt")
		require.NoError(t, err)
		return o.Open(ctx)
	}

	t.Run("WithHeaders", func(t *testing.T) {
		// Headers could leak so the downgrade must be refused
		_, err := open(t, true, false)
		require.ErrorIs(t, err, rest.ErrHTTPSDowngrade)
	})

	t.Run("WithHeadersAllowDowngrade", func(t *testing.T) {
		// Headers could leak so the downgrade is refused even when allowed
		_, err := open(t, true, true)
		require.ErrorIs(t, err, rest.ErrHTTPSDowngrade)
	})

	t.Run("WithoutHeaders", func(t *testing.T) {
		// The transport refuses downgrades by default
		_, err := open(t, false, false)
		require.ErrorIs(t, err, rest.ErrHTTPSDowngrade)
	})

	t.Run("WithoutHeadersAllowDowngrade", func(t *testing.T) {
		// Nothing to leak so the downgrade is followed when allowed
		fd, err := open(t, false, true)
		require.NoError(t, err)
		data, err := io.ReadAll(fd)
		require.NoError(t, err)
		require.NoError(t, fd.Close())
		assert.Equal(t, "hello", string(data))
	})
}

func TestRedirectKeepsHeadersOnSameHostDifferentCase(t *testing.T) {
	// The redirect spells the host differently but it is the same
	// host so the headers must be kept
	var got http.Header
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moved/") {
			http.Redirect(w, r, "http://LOCALHOST:"+port(t, ts)+"/moved"+r.URL.Path, http.StatusFound)
			return
		}
		got = r.Header.Clone()
		_, _ = w.Write([]byte("hello"))
	}))
	defer ts.Close()

	readRedirected(t, "http://localhost:"+port(t, ts))

	require.NotNil(t, got)
	for i := 0; i < len(headers); i += 2 {
		assert.Equal(t, headers[i+1], got.Get(headers[i]))
	}
}

// port returns the port ts is listening on
func port(t *testing.T, ts *httptest.Server) string {
	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	return u.Port()
}

func TestRedirectStripsHeadersAfterHostChange(t *testing.T) {
	// The configured server redirects to a second server which
	// redirects back to the configured server. The headers must not
	// be sent on the way back as the other host chose the path.
	var got http.Header
	var ts *httptest.Server
	bouncer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ts.URL+"/moved"+r.URL.Path, http.StatusFound)
	}))
	defer bouncer.Close()

	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moved/") {
			http.Redirect(w, r, bouncer.URL+r.URL.Path, http.StatusFound)
			return
		}
		got = r.Header.Clone()
		_, _ = w.Write([]byte("hello"))
	}))
	defer ts.Close()

	readRedirected(t, ts.URL)

	require.NotNil(t, got)
	for i := 0; i < len(headers); i += 2 {
		assert.Empty(t, got.Values(headers[i]), "header %q sent after cross-host redirect", headers[i])
	}
}

func TestRedirectStripsHeadersOnHostChange(t *testing.T) {
	// Serve the final response from a second server. httptest servers
	// listen on 127.0.0.1:port so the two servers have different hosts
	// for the purposes of the redirect check.
	var got http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte("hello"))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()

	readRedirected(t, redirector.URL)

	require.NotNil(t, got)
	for i := 0; i < len(headers); i += 2 {
		assert.Empty(t, got.Values(headers[i]), "header %q leaked to redirect target", headers[i])
	}
}

func TestRootCannotChangeHost(t *testing.T) {
	// A root starting with "//" is a network-path reference under the
	// URL standard. It must not be able to move the remote (and the
	// configured headers) to a host other than the configured one.
	var requests int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte("hello"))
	}))
	defer other.Close()

	m := prepareServer(t)
	otherHost := strings.TrimPrefix(other.URL, "http://")
	for _, root := range []string{
		"//" + otherHost + "/",
		"//" + otherHost + "/one%.txt",
		"//" + otherHost,
		"//user:pass@" + otherHost + "/",
	} {
		f, err := NewFs(context.Background(), remoteName, root, m)
		assert.ErrorContains(t, err, "must not change the scheme, host or user", root)
		assert.Nil(t, f, root)
	}
	assert.Equal(t, 0, requests, "request sent to the other host")

	// A same-origin absolute path must still work
	f, err := NewFs(context.Background(), remoteName, "/", m)
	require.NoError(t, err)
	assert.Equal(t, m["url"]+"/", f.String())
}

// TestRetryTransientErrors checks that transient errors (e.g. a
// Cloudflare 524) on directory and head requests are retried by the
// pacer rather than failing or being skipped.
func TestRetryTransientErrors(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	saved := ci.LowLevelRetries
	ci.LowLevelRetries = 3
	defer func() { ci.LowLevelRetries = saved }()

	var (
		mu       sync.Mutex
		dirGets  int
		headGets int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		transient := false
		switch r.Method {
		case http.MethodGet:
			dirGets++
			transient = dirGets <= 2
		case http.MethodHead:
			headGets++
			transient = headGets <= 2
		}
		mu.Unlock()
		if transient {
			http.Error(w, "Gateway Timeout", 524)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="one.txt">one.txt</a></body></html>`))
			return
		}
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	m := configmap.Simple{"url": server.URL + "/"}
	f, err := NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)

	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	require.Equal(t, 1, len(entries))
	assert.Equal(t, "one.txt", entries[0].Remote())

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 3, dirGets, "directory GET should have been retried twice")
	assert.Equal(t, 3, headGets, "head request should have been retried twice")
}

// TestRetryOpen checks that transient errors on the GET request used
// to download an object are retried by the pacer.
func TestRetryOpen(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	saved := ci.LowLevelRetries
	ci.LowLevelRetries = 3
	defer func() { ci.LowLevelRetries = saved }()

	var (
		mu       sync.Mutex
		requests int
		getGets  int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		if r.Method == http.MethodGet {
			getGets++
		}
		mu.Unlock()
		if r.Method == http.MethodGet && requests <= 3 {
			http.Error(w, "Gateway Timeout", 524)
			return
		}
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	}))
	defer server.Close()

	m := configmap.Simple{"url": server.URL + "/"}
	f, err := NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)

	o, err := f.NewObject(context.Background(), "one.txt")
	require.NoError(t, err)
	in, err := o.Open(context.Background())
	require.NoError(t, err)
	body, err := io.ReadAll(in)
	require.NoError(t, err)
	require.NoError(t, in.Close())
	assert.Equal(t, "hello", string(body))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 3, getGets, "GET request should have been retried twice")
}

// TestListStrictListings checks that when an entry fails to be
// stat'd, the default behaviour is to skip it, but with the
// strict_listings option set the listing returns an error instead so
// that the sync delete phase won't run.
func TestListStrictListings(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	saved := ci.LowLevelRetries
	ci.LowLevelRetries = 2
	defer func() { ci.LowLevelRetries = saved }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad.txt" {
			http.Error(w, "Gateway Timeout", 524)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="one.txt">one.txt</a><a href="bad.txt">bad.txt</a></body></html>`))
			return
		}
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Default (lax): the entry which errors is silently skipped
	m := configmap.Simple{"url": server.URL + "/"}
	f, err := NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	require.Equal(t, 1, len(entries))
	assert.Equal(t, "one.txt", entries[0].Remote())

	// strict_listings: the listing returns an error
	m = configmap.Simple{"url": server.URL + "/", "strict_listings": "true"}
	f, err = NewFs(context.Background(), remoteName, "", m)
	require.NoError(t, err)
	_, err = f.List(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad.txt")
	assert.Contains(t, err.Error(), "HTTP Error: 524")
}

type trackingBody struct {
	io.ReadCloser
	onClose func()
	once    sync.Once
}

func (b *trackingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.onClose)
	return err
}

type trackingTransport struct {
	base             http.RoundTripper
	mu               sync.Mutex
	opened           int
	closed           int
	openBodies       int
	leakedBeforeNext int
}

func (tr *trackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	if tr.openBodies > 0 {
		tr.leakedBeforeNext++
	}
	tr.mu.Unlock()

	resp, err := tr.base.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		tr.mu.Lock()
		tr.opened++
		tr.openBodies++
		tr.mu.Unlock()
		resp.Body = &trackingBody{
			ReadCloser: resp.Body,
			onClose: func() {
				tr.mu.Lock()
				tr.closed++
				tr.openBodies--
				tr.mu.Unlock()
			},
		}
	}
	return resp, err
}

func (tr *trackingTransport) stats() (opened, closed, openBodies, leakedBeforeNext int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.opened, tr.closed, tr.openBodies, tr.leakedBeforeNext
}

func wrapTransport(f fs.Fs) *trackingTransport {
	httpFs := f.(*Fs)
	base := httpFs.httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	tr := &trackingTransport{base: base}
	httpFs.httpClient.Transport = tr
	return tr
}

// TestRetryClosesBodyAndSurfacesStatusError verifies that retried error
// responses have their bodies closed before the next attempt and that
// exhausted retries return the underlying HTTP status error rather than
// a generic retry error.
func TestRetryClosesBodyAndSurfacesStatusError(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	saved := ci.LowLevelRetries
	ci.LowLevelRetries = 2
	defer func() { ci.LowLevelRetries = saved }()

	t.Run("ReadDirExhausted", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Gateway Timeout", 524)
		}))
		defer server.Close()

		f, err := NewFs(context.Background(), remoteName, "", configmap.Simple{"url": server.URL + "/"})
		require.NoError(t, err)
		tr := wrapTransport(f)

		_, err = f.List(context.Background(), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP Error: 524")
		assert.NotContains(t, err.Error(), "needs retry")

		opened, closed, openBodies, leaked := tr.stats()
		assert.Equal(t, 2, opened)
		assert.Equal(t, 2, closed)
		assert.Zero(t, openBodies)
		assert.Zero(t, leaked)
	})

	t.Run("HeadExhausted", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Gateway Timeout", 524)
		}))
		defer server.Close()

		f, err := NewFs(context.Background(), remoteName, "", configmap.Simple{"url": server.URL + "/"})
		require.NoError(t, err)
		tr := wrapTransport(f)

		_, err = f.NewObject(context.Background(), "one.txt")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP Error: 524")
		assert.NotContains(t, err.Error(), "needs retry")

		opened, closed, openBodies, leaked := tr.stats()
		assert.Equal(t, 2, opened)
		assert.Equal(t, 2, closed)
		assert.Zero(t, openBodies)
		assert.Zero(t, leaked)
	})

	t.Run("OpenExhausted", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Error(w, "Gateway Timeout", 524)
		}))
		defer server.Close()

		f, err := NewFs(context.Background(), remoteName, "", configmap.Simple{"url": server.URL + "/"})
		require.NoError(t, err)
		tr := wrapTransport(f)

		o, err := f.NewObject(context.Background(), "one.txt")
		require.NoError(t, err)

		_, err = o.Open(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP Error: 524")
		assert.NotContains(t, err.Error(), "needs retry")

		opened, closed, openBodies, leaked := tr.stats()
		assert.Equal(t, 3, opened)
		assert.Equal(t, 3, closed)
		assert.Zero(t, openBodies)
		assert.Zero(t, leaked)
	})

	t.Run("OpenRetryClosesBeforeNextAttempt", func(t *testing.T) {
		savedRetries := ci.LowLevelRetries
		ci.LowLevelRetries = 3
		defer func() { ci.LowLevelRetries = savedRetries }()
		var (
			mu   sync.Mutex
			gets int
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusOK)
				return
			}
			mu.Lock()
			gets++
			attempt := gets
			mu.Unlock()
			if attempt <= 2 {
				http.Error(w, "Gateway Timeout", 524)
				return
			}
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hello"))
		}))
		defer server.Close()

		f, err := NewFs(context.Background(), remoteName, "", configmap.Simple{"url": server.URL + "/"})
		require.NoError(t, err)
		tr := wrapTransport(f)

		o, err := f.NewObject(context.Background(), "one.txt")
		require.NoError(t, err)
		in, err := o.Open(context.Background())
		require.NoError(t, err)
		body, err := io.ReadAll(in)
		require.NoError(t, err)
		require.NoError(t, in.Close())
		assert.Equal(t, "hello", string(body))

		opened, closed, openBodies, leaked := tr.stats()
		assert.Equal(t, 4, opened)
		assert.Equal(t, 4, closed)
		assert.Zero(t, openBodies)
		assert.Zero(t, leaked)
	})
}
