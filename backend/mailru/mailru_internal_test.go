package mailru

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/mailru/mrhash"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/text/unicode/norm"
)

// TestUploadRetry checks that an upload from a seekable pooled buffer
// whose first attempt fails with a retriable error is retried with the
// full body rather than the drained reader.
func TestUploadRetry(t *testing.T) {
	content := bytes.Repeat([]byte("mailru"), 512)
	wantHash := mrhash.Sum(content)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if attempts.Add(1) == 1 {
			// Drop the connection so the client sees a retriable error
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
			return
		}
		assert.Equal(t, content, body, "retried upload should re-send the full body")
		_, _ = w.Write([]byte(hex.EncodeToString(wantHash) + "\n"))
	}))
	defer server.Close()

	ctx := context.Background()
	f := &Fs{
		srv:         rest.NewClient(server.Client()),
		source:      oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"}),
		pacer:       fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(10*time.Millisecond))),
		shardURL:    server.URL,
		shardExpiry: time.Now().Add(time.Hour),
	}
	o := &Object{fs: f, remote: "remote"}

	rw := multipart.NewRW()
	defer func() { _ = rw.Close() }()
	_, err := rw.Write(content)
	require.NoError(t, err)

	gotHash, err := o.upload(ctx, rw, int64(len(content)))
	require.NoError(t, err)
	assert.Equal(t, wantHash, gotHash)
	assert.Equal(t, int32(2), attempts.Load(), "expected exactly one failed attempt and one retry")
}

// TestAbsPathNormalizesNFC checks that server-facing paths use NFC, since
// Mail.ru rejects names in NFD form (e.g. names coming from macOS Finder).
func TestAbsPathNormalizesNFC(t *testing.T) {
	nfdRoot := norm.NFD.String("корень-й")
	nfcRoot := norm.NFC.String("корень-й")
	nfd := norm.NFD.String("тест-й")
	nfc := norm.NFC.String("тест-й")
	f := &Fs{root: nfdRoot}

	require.NotEqual(t, nfdRoot, nfcRoot, "test root must actually be in NFD form")
	require.NotEqual(t, nfd, nfc, "test input must actually be in NFD form")
	assert.Equal(t, "/"+nfcRoot+"/"+nfc, f.absPath(nfd))
	// An already NFC path comes back unchanged.
	assert.Equal(t, "/"+nfcRoot+"/"+nfc, f.absPath(nfc))
	// A plain ASCII path comes back unchanged too.
	assert.Equal(t, "/"+nfcRoot+"/plain/ascii", f.absPath("plain/ascii"))
}

// TestRelPathNormalizesNFC checks that relPath accepts paths in NFD form
// once f.root is NFC, and leaves NFC and ASCII paths unchanged.
func TestRelPathNormalizesNFC(t *testing.T) {
	nfdRoot := norm.NFD.String("корень-й")
	nfcRoot := norm.NFC.String("корень-й")
	nfd := norm.NFD.String("тест-й")
	nfc := norm.NFC.String("тест-й")
	f := &Fs{root: nfcRoot}

	require.NotEqual(t, nfdRoot, nfcRoot, "test root must actually be in NFD form")
	require.NotEqual(t, nfd, nfc, "test input must actually be in NFD form")

	got, err := f.relPath("/" + nfdRoot + "/" + nfd)
	require.NoError(t, err)
	assert.Equal(t, nfc, got, "NFD argument under the NFC root should be accepted")

	got, err = f.relPath("/" + nfcRoot + "/" + nfc)
	require.NoError(t, err)
	assert.Equal(t, nfc, got, "already NFC path should come back unchanged")

	got, err = f.relPath("/" + nfcRoot + "/plain/ascii")
	require.NoError(t, err)
	assert.Equal(t, "plain/ascii", got, "plain ASCII path should come back unchanged")
}

// testToken is a valid stored token so that NewFs skips the network
// authorization flow.
const testToken = `{"access_token":"token","token_type":"Bearer","refresh_token":"refresh"}`

// TestNewFsNormalizesRootNFC checks that NewFs normalizes an NFD configured
// root to NFC. The trailing slash makes NewFs treat the root as a directory
// and skip the file check, which would need a call to the API server.
func TestNewFsNormalizesRootNFC(t *testing.T) {
	nfdRoot := norm.NFD.String("корень-й")
	nfcRoot := norm.NFC.String("корень-й")
	require.NotEqual(t, nfdRoot, nfcRoot, "test root must actually be in NFD form")

	f, err := NewFs(context.Background(), "test", "/"+nfdRoot+"/", configmap.Simple{
		config.ConfigToken: testToken,
	})
	require.NoError(t, err)
	assert.Equal(t, nfcRoot, f.(*Fs).root)
}

// TestParseRootNormalizesNFC pins both root transformations NewFs applies:
// a configured root becomes NFC, and a root which turns out to be a file
// (the file check branch) is replaced by its parent directory, still NFC.
// The branch itself needs a network call to decide, so this exercises the
// shared helper instead of NewFs.
func TestParseRootNormalizesNFC(t *testing.T) {
	nfdRoot := norm.NFD.String("корень-й")
	nfcRoot := norm.NFC.String("корень-й")
	nfdFile := nfdRoot + "/" + norm.NFD.String("файл-й")
	require.NotEqual(t, nfdRoot, nfcRoot, "test root must actually be in NFD form")

	// Directory root, as NewFs sees it before the file check.
	assert.Equal(t, nfcRoot, parseRoot(nfdRoot, false))
	assert.Equal(t, nfcRoot, parseRoot("/"+nfdRoot+"/", false))
	// File check branch: the parent is taken from the normalized path.
	assert.Equal(t, nfcRoot, parseRoot(nfdFile, true))
	// Already NFC and plain ASCII roots are returned unchanged.
	assert.Equal(t, nfcRoot, parseRoot(nfcRoot, false))
	assert.Equal(t, "plain/ascii", parseRoot("plain/ascii", false))
}
