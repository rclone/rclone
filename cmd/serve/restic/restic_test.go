// Serve restic tests set up a server and run the integration tests
// for restic against it.

package restic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/all"
	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/cmd/serve/servetest"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testBindAddress = "localhost:0"
	resticSource    = "../../../../../restic/restic"
)

func newOpt() Options {
	opt := Opt
	opt.HTTP.ListenAddr = []string{testBindAddress}
	return opt
}

// TestRestic runs the restic server then runs the unit tests for the
// restic remote against it.
//
// Requires the restic source code in the location indicated by resticSource.
func TestResticIntegration(t *testing.T) {
	ctx := context.Background()
	_, err := os.Stat(resticSource)
	if err != nil {
		t.Skipf("Skipping test as restic source not found: %v", err)
	}

	opt := newOpt()

	fstest.Initialise()

	fremote, _, clean, err := fstest.RandomRemote()
	assert.NoError(t, err)
	defer clean()

	err = fremote.Mkdir(context.Background(), "")
	assert.NoError(t, err)

	// Start the server
	s, err := newServer(ctx, fremote, &opt)
	require.NoError(t, err)
	go func() {
		require.NoError(t, s.Serve())
	}()
	testURL := s.server.URLs()[0]
	defer func() {
		_ = s.Shutdown()
	}()

	// Change directory to run the tests
	err = os.Chdir(resticSource)
	require.NoError(t, err, "failed to cd to restic source code")

	// Run the restic tests
	runTests := func(path string) {
		args := []string{"test", "./internal/backend/rest", "-run", "TestBackendRESTExternalServer", "-count=1"}
		if testing.Verbose() {
			args = append(args, "-v")
		}
		cmd := exec.Command("go", args...)
		cmd.Env = append(os.Environ(),
			"RESTIC_TEST_REST_REPOSITORY=rest:"+testURL+path,
			"GO111MODULE=on",
		)
		out, err := cmd.CombinedOutput()
		if len(out) != 0 {
			t.Logf("\n----------\n%s----------\n", string(out))
		}
		assert.NoError(t, err, "Running restic integration tests")
	}

	// Run the tests with no path
	runTests("")
	//... and again with a path
	runTests("potato/sausage/")

}

func TestMakeRemote(t *testing.T) {
	for _, test := range []struct {
		in, want string
	}{
		{"/", ""},
		{"/data", "data"},
		{"/data/", "data"},
		{"/data/1", "data/1"},
		{"/data/12", "data/12/12"},
		{"/data/123", "data/12/123"},
		{"/data/123/", "data/12/123"},
		{"/data/abcdef", "data/ab/abcdef"},
		{"/data/config", "data/config"},
		{"/data/data/", "data/data"},
		{"/data/index/", "data/index"},
		{"/data/keys/", "data/keys"},
		{"/data/locks/", "data/locks"},
		{"/data/snapshots/", "data/snapshots"},
		{"/data/data/abcdef", "data/data/ab/abcdef"},
		{"/repo/data/config", "repo/data/config"},
		{"/repo/data/keys/", "repo/data/keys"},
		{"/repo/data/data/abcdef", "repo/data/data/ab/abcdef"},
		{"/keys", "keys"},
		{"/keys/1", "keys/1"},
		{"/keys/12", "keys/12"},
		{"/keys/123", "keys/123"},
	} {
		r := httptest.NewRequest("GET", test.in, nil)
		w := httptest.NewRecorder()
		next := http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
			remote, ok := request.Context().Value(ContextRemoteKey).(string)
			assert.True(t, ok, "Failed to get remote from context")
			assert.Equal(t, test.want, remote, test.in)
		})
		got := WithRemote(next)
		got.ServeHTTP(w, r)
	}
}

func TestResticDataRepository(t *testing.T) {
	for _, repo := range []string{"data", "repo/data"} {
		t.Run(repo, func(t *testing.T) {
			tempdir := t.TempDir()
			f := cmd.NewFsSrc([]string{tempdir})
			opt := newOpt()
			s, err := newServer(context.Background(), f, &opt)
			require.NoError(t, err)
			handler := s.server.Router().ServeHTTP
			checkRequest(t, handler, newRequest(t, "POST", "/"+repo+"/?create=true", nil),
				[]wantFunc{wantCode(http.StatusOK)})

			const id = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
			for _, object := range []struct {
				url, remote string
			}{
				{"config", "config"},
				{"keys/" + id, "keys/" + id},
				{"data/" + id, "data/ab/" + id},
			} {
				url := "/" + repo + "/" + object.url
				checkRequest(t, handler, newRequest(t, "POST", url, strings.NewReader("test content")),
					[]wantFunc{wantCode(http.StatusOK)})
				checkRequest(t, handler, newRequest(t, "GET", url, nil),
					[]wantFunc{wantCode(http.StatusOK), wantBody("test content")})
				content, err := os.ReadFile(filepath.Join(tempdir, repo, object.remote))
				require.NoError(t, err)
				assert.Equal(t, "test content", string(content))
			}

			for _, dir := range []string{"keys", "data"} {
				checkRequest(t, handler, newRequest(t, "GET", "/"+repo+"/"+dir+"/", nil),
					[]wantFunc{wantCode(http.StatusOK), func(t testing.TB, res *httptest.ResponseRecorder) {
						assert.JSONEq(t, `[{"name":"`+id+`","size":12}]`, res.Body.String())
					}})
			}
		})
	}
}

type listErrorFs struct {
	fs.Fs
}

func (f *listErrorFs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	return fs.DirEntries{}, errors.New("oops")
}

func TestListErrors(t *testing.T) {
	ctx := context.Background()
	// setup rclone with a local backend in a temporary directory
	tempdir := t.TempDir()
	opt := newOpt()

	// make a new file system in the temp dir
	f := &listErrorFs{Fs: cmd.NewFsSrc([]string{tempdir})}
	s, err := newServer(ctx, f, &opt)
	require.NoError(t, err)
	router := s.server.Router()

	req := newRequest(t, "GET", "/test/snapshots/", nil)
	checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(http.StatusInternalServerError)})
}

type newObjectErrorFs struct {
	fs.Fs
	err error
}

func (f *newObjectErrorFs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	return nil, f.err
}

func TestServeErrors(t *testing.T) {
	ctx := context.Background()
	// setup rclone with a local backend in a temporary directory
	tempdir := t.TempDir()
	opt := newOpt()

	// make a new file system in the temp dir
	f := &newObjectErrorFs{Fs: cmd.NewFsSrc([]string{tempdir})}
	s, err := newServer(ctx, f, &opt)
	require.NoError(t, err)
	router := s.server.Router()

	f.err = errors.New("oops")
	req := newRequest(t, "GET", "/test/config", nil)
	checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(http.StatusInternalServerError)})

	f.err = fs.ErrorObjectNotFound
	checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(http.StatusNotFound)})
}

func TestDeleteErrors(t *testing.T) {
	ctx := context.Background()
	// setup rclone with a local backend in a temporary directory
	tempdir := t.TempDir()
	opt := newOpt()

	// make a new file system in the temp dir
	f := &newObjectErrorFs{Fs: cmd.NewFsSrc([]string{tempdir})}
	s, err := newServer(ctx, f, &opt)
	require.NoError(t, err)
	router := s.server.Router()

	// a lookup failure that is not "not found" must be a 500 so
	// restic retries the delete instead of treating it as final
	f.err = errors.New("oops")
	req := newRequest(t, "DELETE", "/test/locks/0123456789abcdef", nil)
	checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(http.StatusInternalServerError)})

	f.err = fs.ErrorObjectNotFound
	checkRequest(t, router.ServeHTTP, req, []wantFunc{wantCode(http.StatusNotFound)})
}

func TestRc(t *testing.T) {
	servetest.TestRc(t, rc.Params{
		"type": "restic",
	})
}

func TestResticListObjectsFilesFromNoTraverse(t *testing.T) {
	tempdir := t.TempDir()
	f := cmd.NewFsSrc([]string{tempdir})
	opt := newOpt()
	s, err := newServer(context.Background(), f, &opt)
	require.NoError(t, err)
	handler := s.server.Router().ServeHTTP

	checkRequest(t, handler, newRequest(t, "POST", "/?create=true", nil),
		[]wantFunc{wantCode(http.StatusOK)})

	const (
		keyID  = "87e9d4f7ab691e619be0cc61dff1dd7b7773706eeb84278995fa429ce5a053e8"
		dataID = "664771e7cb8636443ec5f032be25075541ecc3f0787b81c5f75150cecfc007d1"
		snapID = "73b489e4d1e20c2cb7fc8eaefa6f98b0d0b7309d1464ad2a2d67cf91a0e91313"
	)

	for _, object := range []struct {
		url     string
		content string
	}{
		{"/config", "cfg"},
		{"/keys/" + keyID, "key-data"},
		{"/data/" + dataID, "pack-data"},
		{"/snapshots/" + snapID, "snap-data"},
	} {
		checkRequest(t, handler, newRequest(t, "POST", object.url, strings.NewReader(object.content)),
			[]wantFunc{wantCode(http.StatusOK)})
	}

	ctx, ci := fs.AddConfig(context.Background())
	ci.NoTraverse = true
	fi, err := filter.NewFilter(nil)
	require.NoError(t, err)
	for _, remote := range []string{
		"config",
		"keys/" + keyID,
		"data/" + dataID[:2] + "/" + dataID,
		"snapshots/" + snapID,
	} {
		require.NoError(t, fi.AddFile(remote))
	}
	ctx = filter.ReplaceConfig(ctx, fi)

	for _, tc := range []struct {
		dir  string
		want string
	}{
		{"keys", `[{"name":"` + keyID + `","size":8}]`},
		{"data", `[{"name":"` + dataID + `","size":9}]`},
		{"snapshots", `[{"name":"` + snapID + `","size":9}]`},
		{"locks", `[]`},
	} {
		req := newRequest(t, "GET", "/"+tc.dir+"/", nil).WithContext(ctx)
		checkRequest(t, handler, req, []wantFunc{
			wantCode(http.StatusOK),
			func(t testing.TB, res *httptest.ResponseRecorder) {
				assert.JSONEq(t, tc.want, res.Body.String(), "dir=%s", tc.dir)
			},
		})
	}
}
