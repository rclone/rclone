//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/protondrive/sdk/fakeproton"
	"github.com/rclone/rclone/lib/readers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testOptions(server *fakeproton.Server) Options {
	creds := new(Credentials)
	return Options{
		Username:        fakeproton.Username,
		Password:        fakeproton.Password,
		TwoFactorCode:   func() (string, error) { return "", nil },
		AppVersion:      "external-drive-rclone@1.0.0-stable",
		Transport:       server,
		LoadCredentials: func() Credentials { return *creds },
		SaveCredentials: func(c Credentials) { *creds = c },
	}
}

func newTestClient(t *testing.T, opt Options) *Client {
	c, err := New(context.Background(), opt)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func randomData(size int) []byte {
	data := make([]byte, size)
	rand.New(rand.NewSource(int64(size))).Read(data)
	return data
}

func TestFiles(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t, testOptions(fakeproton.New()))
	root := c.Root()
	assert.Equal(t, TypeFolder, root.Type)
	modified := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

	folder, err := c.CreateFolder(ctx, root.UID, "folder")
	require.NoError(t, err)
	assert.Equal(t, "folder", folder.Name)
	assert.Equal(t, root.UID, folder.ParentUID)

	for _, size := range []int{0, 1, 1000, 200_000, 9 << 20} {
		data := randomData(size)
		uid, err := c.Upload(ctx, bytes.NewReader(data), Upload{
			ParentUID: folder.UID, Name: "file", MediaType: "text/plain", Size: int64(size), Modified: modified,
		})
		require.NoError(t, err, size)
		node, err := c.Get(ctx, uid)
		require.NoError(t, err)
		assert.EqualValues(t, size, *node.Size)
		assert.True(t, modified.Equal(node.Modified))
		assert.Equal(t, "text/plain", node.MediaType)
		read, err := io.ReadAll(c.Download(ctx, uid, 0, -1))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(data, read))
		require.NoError(t, c.Trash(ctx, uid))
	}
}

func upload(t *testing.T, c *Client, name string, data []byte) string {
	uid, err := c.Upload(context.Background(), bytes.NewReader(data), Upload{
		ParentUID: c.Root().UID, Name: name, MediaType: "text/plain", Size: int64(len(data)), Modified: time.Now(),
	})
	require.NoError(t, err)
	return uid
}

func TestRanges(t *testing.T) {
	c := newTestClient(t, testOptions(fakeproton.New()))
	data := randomData(9 << 20)
	uid := upload(t, c, "file", data)
	for _, r := range [][2]int64{{0, 10}, {4<<20 - 5, 10}, {8 << 20, -1}, {5, 6 << 20}, {9<<20 - 1, 1}, {9 << 20, -1}, {100, 0}} {
		in := c.Download(context.Background(), uid, r[0], r[1])
		read, err := io.ReadAll(in)
		require.NoError(t, err, r)
		require.NoError(t, in.Close())
		want := data[r[0]:]
		if r[1] >= 0 {
			want = want[:r[1]]
		}
		assert.True(t, bytes.Equal(want, read), r)
	}
	// More than the SDK allows at once, if they weren't released
	for range 30 {
		in := c.Download(context.Background(), uid, 0, -1)
		_, err := io.ReadFull(in, make([]byte, 10))
		require.NoError(t, err)
		require.NoError(t, in.Close())
	}
}

func TestRevisionAndUnknownSize(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t, testOptions(fakeproton.New()))
	uid := upload(t, c, "file", randomData(100))
	for _, size := range []int{0, 2000, 300_000, 5 << 20} {
		for _, declared := range []int64{int64(size), -1} {
			data := randomData(size)
			got, err := c.Upload(ctx, bytes.NewReader(data), Upload{UID: uid, MediaType: "text/plain", Size: declared, Modified: time.Now()})
			require.NoError(t, err)
			assert.Equal(t, uid, got)
			read, err := io.ReadAll(c.Download(ctx, uid, 0, -1))
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, read), "%d %d", size, declared)
			node, err := c.Get(ctx, uid)
			require.NoError(t, err)
			assert.EqualValues(t, size, *node.Size)
		}
	}
	// The wrong size
	for _, size := range []int64{99, 101} {
		_, err := c.Upload(ctx, bytes.NewReader(randomData(100)), Upload{UID: uid, Size: size, Modified: time.Now()})
		assert.Error(t, err)
	}
}

func TestRenameMoveCopy(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t, testOptions(fakeproton.New()))
	root := c.Root().UID
	a := upload(t, c, "a", []byte("a"))
	b := upload(t, c, "b", []byte("b"))
	folder, err := c.CreateFolder(ctx, root, "folder")
	require.NoError(t, err)

	empty, err := c.IsEmpty(ctx, folder.UID)
	require.NoError(t, err)
	assert.True(t, empty)

	_, err = c.Move(ctx, a, root, "b")
	assert.True(t, IsAlreadyExists(err))
	_, err = c.CreateFolder(ctx, root, "folder")
	assert.True(t, IsAlreadyExists(err))
	_, err = c.Upload(ctx, bytes.NewReader(nil), Upload{ParentUID: root, Name: "a", Modified: time.Now()})
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.False(t, e.IsDraft)
	assert.False(t, e.Retry())

	_, err = c.Move(ctx, a, folder.UID, "c é")
	require.NoError(t, err)
	copied, err := c.Copy(ctx, a, root, "copy")
	require.NoError(t, err)
	read, err := io.ReadAll(c.Download(ctx, copied, 0, -1))
	require.NoError(t, err)
	assert.Equal(t, "a", string(read))
	_, err = c.Copy(ctx, a, root, "b")
	assert.True(t, IsAlreadyExists(err), err)

	names := func(uid string) (names []string) {
		nodes, err := c.List(ctx, uid)
		require.NoError(t, err)
		for _, node := range nodes {
			names = append(names, node.Name)
		}
		return names
	}
	assert.ElementsMatch(t, []string{"b", "folder", "copy"}, names(root))
	assert.Equal(t, []string{"c é"}, names(folder.UID))
	empty, err = c.IsEmpty(ctx, folder.UID)
	require.NoError(t, err)
	assert.False(t, empty)

	require.NoError(t, c.Trash(ctx, b))
	assert.ElementsMatch(t, []string{"folder", "copy"}, names(root))
	require.NoError(t, c.EmptyTrash(ctx))
	_, err = c.Get(ctx, b)
	assert.Error(t, err)
	total, used, err := c.Usage(ctx)
	require.NoError(t, err)
	assert.Positive(t, used)
	assert.Greater(t, total, used)
}

func TestSessions(t *testing.T) {
	ctx := context.Background()
	server := fakeproton.New()
	opt := testOptions(server)
	c := newTestClient(t, opt)
	require.Equal(t, 1, server.Logins())

	// Another client can use the saved session
	second := newTestClient(t, opt)
	require.Equal(t, 1, server.Logins())

	server.ExpireTokens(false)
	upload(t, c, "a", randomData(9<<20))
	assert.Equal(t, 1, server.Requests("POST /auth/v4/refresh"))
	// It can't refresh with the used token but finds the new one
	_, err := second.List(ctx, second.Root().UID)
	require.NoError(t, err)
	assert.Equal(t, 1, server.Logins())

	server.ExpireTokens(true)
	_, err = c.List(ctx, c.Root().UID)
	require.NoError(t, err)
	assert.Equal(t, 2, server.Logins())

	require.NoError(t, c.Logout(ctx))
	assert.Equal(t, Credentials{}, opt.LoadCredentials())
	_, err = New(ctx, func() Options { opt.Password = "wrong"; return opt }())
	assert.ErrorContains(t, err, "Incorrect login credentials")
	assert.Equal(t, 2, server.Logins())
}

func TestTwoFactorAndMailboxPassword(t *testing.T) {
	server := fakeproton.NewTwoPassword()
	server.TwoFactor = true
	opt := testOptions(server)
	_, err := New(context.Background(), opt)
	assert.ErrorIs(t, err, ErrNo2FA)
	opt.TwoFactorCode = func() (string, error) { return fakeproton.TwoFactorCode, nil }
	_, err = New(context.Background(), opt)
	assert.ErrorIs(t, err, ErrNoMailboxPassword)
	opt.MailboxPassword = fakeproton.MailboxPassword
	c := newTestClient(t, opt)
	upload(t, c, "a", []byte("a"))
	_, err = New(context.Background(), func() Options {
		opt.MailboxPassword = "wrong"
		opt.LoadCredentials = func() Credentials { return Credentials{} }
		return opt
	}())
	assert.ErrorContains(t, err, "failed to unlock the user keys")
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestCancelUpload(t *testing.T) {
	server := fakeproton.New()
	c := newTestClient(t, testOptions(server))
	ctx, cancel := context.WithCancel(context.Background())
	returned := false
	n := 0
	_, err := c.Upload(ctx, readerFunc(func(p []byte) (int, error) {
		assert.False(t, returned)
		if n += len(p); n > 10<<20 {
			cancel()
		}
		return len(p), nil
	}), Upload{ParentUID: c.Root().UID, Name: "a", Size: 1 << 30, Modified: time.Now()})
	returned = true
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, server.Drafts())

	// Read errors are passed on and clean up too
	for _, readErr := range []error{io.ErrClosedPipe, io.ErrUnexpectedEOF} {
		for _, size := range []int64{-1, 1 << 30} {
			in := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), readers.ErrorReader{Err: readErr})
			_, err = c.Upload(context.Background(), in, Upload{ParentUID: c.Root().UID, Name: "a", Size: size, Modified: time.Now()})
			assert.ErrorIs(t, err, readErr)
			assert.Zero(t, server.Drafts())
		}
	}
	upload(t, c, "a", randomData(1<<20))
}

// Cancelling between the two requests of a move must not leave it half done
func TestCancelMove(t *testing.T) {
	server := fakeproton.New()
	c := newTestClient(t, testOptions(server))
	uid := upload(t, c, "old", []byte("a"))
	folder, err := c.CreateFolder(context.Background(), c.Root().UID, "folder")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	server.Intercept = func(req *http.Request) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/rename") {
			cancel()
		}
		return nil
	}
	_, err = c.Move(ctx, uid, folder.UID, "new")
	server.Intercept = nil
	assert.ErrorIs(t, err, context.Canceled)
	node, err := c.Get(context.Background(), uid)
	require.NoError(t, err)
	assert.Equal(t, "new", node.Name)
	assert.Equal(t, folder.UID, node.ParentUID)
}

func TestCorruption(t *testing.T) {
	server := fakeproton.New()
	c := newTestClient(t, testOptions(server))
	for _, size := range []int{1000, 5 << 20} {
		uid := upload(t, c, "a", randomData(size))
		server.CorruptBlocks()
		_, err := io.ReadAll(c.Download(context.Background(), uid, 0, -1))
		assert.Error(t, err)
		t.Log(err)
		_, err = io.ReadAll(c.Download(context.Background(), uid, 0, 500))
		assert.Error(t, err)
		t.Log(err)
		require.NoError(t, c.Trash(context.Background(), uid))
	}
}

func TestChangesByOthers(t *testing.T) {
	ctx := context.Background()
	opt := testOptions(fakeproton.New())
	a, b := newTestClient(t, opt), newTestClient(t, opt)
	uid := upload(t, a, "old", []byte("a"))
	for _, name := range []string{"old", "new"} {
		_, err := a.Move(ctx, uid, a.Root().UID, name)
		require.NoError(t, err)
		node, err := b.Get(ctx, uid)
		require.NoError(t, err)
		assert.Equal(t, name, node.Name)
	}
	for name, want := range map[string]bool{"old": true, "new": false} {
		available, err := b.IsNameAvailable(ctx, b.Root().UID, name)
		require.NoError(t, err)
		assert.Equal(t, want, available, name)
	}
}

func TestFailedRevision(t *testing.T) {
	server := fakeproton.New()
	c := newTestClient(t, testOptions(server))
	uid := upload(t, c, "a", []byte("old"))
	in := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), readers.ErrorReader{Err: io.ErrClosedPipe})
	_, err := c.Upload(context.Background(), in, Upload{UID: uid, Size: 1 << 30, Modified: time.Now()})
	assert.ErrorIs(t, err, io.ErrClosedPipe)
	assert.Zero(t, server.Drafts())
	content, err := io.ReadAll(c.Download(context.Background(), uid, 0, -1))
	require.NoError(t, err)
	assert.Equal(t, "old", string(content))
}

func TestClosed(t *testing.T) {
	c := newTestClient(t, testOptions(fakeproton.New()))
	c.Close()
	_, err := c.List(context.Background(), c.Root().UID)
	assert.ErrorIs(t, err, errClosed)
}

func BenchmarkNew(b *testing.B) {
	opt := testOptions(fakeproton.New())
	for b.Loop() {
		c, err := New(context.Background(), opt)
		require.NoError(b, err)
		c.Close()
	}
}

func BenchmarkUpload(b *testing.B) {
	c, err := New(context.Background(), testOptions(fakeproton.New()))
	require.NoError(b, err)
	defer c.Close()
	data := randomData(64 << 20)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		_, err = c.Upload(context.Background(), bytes.NewReader(data), Upload{ParentUID: c.Root().UID, Name: strconv.Itoa(rand.Int()), Size: int64(len(data)), Modified: time.Now()})
		require.NoError(b, err)
	}
}

func BenchmarkDownload(b *testing.B) {
	c, err := New(context.Background(), testOptions(fakeproton.New()))
	require.NoError(b, err)
	defer c.Close()
	data := randomData(64 << 20)
	uid, err := c.Upload(context.Background(), bytes.NewReader(data), Upload{ParentUID: c.Root().UID, Name: "a", Size: int64(len(data)), Modified: time.Now()})
	require.NoError(b, err)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		_, err := io.Copy(io.Discard, c.Download(context.Background(), uid, 0, -1))
		require.NoError(b, err)
	}
}

func BenchmarkList(b *testing.B) {
	c, err := New(context.Background(), testOptions(fakeproton.New()))
	require.NoError(b, err)
	defer c.Close()
	for i := range 200 {
		_, err = c.Upload(context.Background(), bytes.NewReader([]byte("x")), Upload{ParentUID: c.Root().UID, Name: strconv.Itoa(i), Size: 1, Modified: time.Now()})
		require.NoError(b, err)
	}
	for b.Loop() {
		b.StopTimer()
		cold, err := New(context.Background(), *c.session.opt)
		require.NoError(b, err)
		b.StartTimer()
		nodes, err := cold.List(context.Background(), cold.Root().UID)
		require.NoError(b, err)
		require.Len(b, nodes, 200)
		b.StopTimer()
		cold.Close()
		b.StartTimer()
	}
}

func TestVersion(t *testing.T) {
	var pkg struct{ Dependencies map[string]string }
	data, err := os.ReadFile("js/package.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &pkg))
	assert.Equal(t, pkg.Dependencies["@protontech/drive-sdk"], Version)
	assert.Contains(t, bundle, `version: "`+Version+`"`)
}
