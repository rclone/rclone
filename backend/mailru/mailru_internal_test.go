package mailru

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/mailru/mrhash"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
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

// A password which isn't obscured gives an error rather than ending
// the process
func TestNewFsBadPassword(t *testing.T) {
	_, err := NewFs(context.Background(), "test", "", configmap.Simple{"user": "user", "pass": "not obscured"})
	assert.ErrorContains(t, err, "pass")
}

func TestAuthorizeWithoutConfigFile(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "password", r.FormValue("grant_type"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh","token_type":"Bearer","refresh_token":"refresh"}`)
	}))
	defer server.Close()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	tr := fshttp.NewTransport(ctx)
	tr.SetRequestFilter(func(r *http.Request) {
		r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	})
	f := &Fs{cli: &http.Client{Transport: tr}, m: configmap.New()}
	require.NoError(t, f.authorize(ctx, false))
	token, err := f.accessToken()
	require.NoError(t, err)
	assert.Equal(t, "fresh", token)
}

func TestMailruBackends(t *testing.T) {
	ctx := context.Background()
	const config = `,token='{"access_token":"test","token_type":"Bearer","refresh_token":"test"}':/`
	regular, err := fs.NewFs(ctx, ":mailru"+config)
	require.NoError(t, err)
	workspace, err := fs.NewFs(ctx, ":mailru-vkworkspace"+config)
	require.NoError(t, err)
	assert.Equal(t, "mailru", fs.FindFromFs(regular).Name)
	assert.Equal(t, "mailru-vkworkspace", fs.FindFromFs(workspace).Name)
	assert.NotSame(t, fs.FindFromFs(regular).Options.Get("user"), fs.FindFromFs(workspace).Options.Get("user"))

	for _, tc := range []struct {
		version string
		remote  fs.Fs
		base    *Fs
	}{
		{"m1", regular, regular.(*Fs)},
		{"v2", workspace, workspace.(*workspaceFs).Fs},
	} {
		t.Run(tc.version, func(t *testing.T) {
			var retried atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "test", r.URL.Query().Get("access_token"))
				switch r.Method + " " + r.URL.Path {
				case "GET /api/" + tc.version + "/file":
					if r.FormValue("home") == "/missing" {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"status":404,"body":{"home":{"error":"not_exists"}}}`)
						return
					}
					_, _ = io.WriteString(w, `{"body":{"home":"/copy","kind":"file","hash":"0000000000000000000000000000000000000000","mtime":123}}`)
				case "POST /api/" + tc.version + "/folder":
					if r.FormValue("home") == "/team" {
						_, _ = io.WriteString(w, `{"body":{"home":"/team","type":"folder","kind":"domain-folder","list":[]}}`)
						return
					}
					assert.Equal(t, "/", r.FormValue("home"))
					if !retried.Swap(true) {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if r.FormValue("offset") == "1" {
						_, _ = io.WriteString(w, `{"body":{"kind":"folder","count":{"files":1,"folders":1},"list":[{"home":"/team","type":"folder","kind":"domain-folder"}]}}`)
						return
					}
					_, _ = io.WriteString(w, `{"body":{"kind":"folder","count":{"files":1,"folders":1},"list":[{"home":"/file0","kind":"file","hash":"0000000000000000000000000000000000000000","mtime":123}]}}`)
				case "GET /api/" + tc.version + "/user":
					_, _ = io.WriteString(w, `{"body":{"cloud":{"space":{"bytes_total":100,"bytes_used":20}}}}`)
				case "POST /api/" + tc.version + "/file/copy":
					_, _ = io.WriteString(w, `{"status":200,"body":"/copy"}`)
				case "POST /api/" + tc.version + "/file/remove":
					_, _ = io.WriteString(w, `{"status":200}`)
				case "POST /api/" + tc.version + "/file/publish":
					_, _ = io.WriteString(w, `{"status":200,"body":"example"}`)
				case "POST /api/" + tc.version + "/trashbin/empty":
					if tc.version == "m1" {
						_, _ = io.WriteString(w, `{"status":"200"}`)
					} else {
						_, _ = io.WriteString(w, `{"status":200}`)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			u, err := url.Parse(server.URL)
			require.NoError(t, err)
			tc.base.srv.SetSigner(func(r *http.Request) error {
				r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
				return nil
			})
			tc.base.pacer = fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond)))
			entries, err := tc.remote.List(ctx, "")
			require.NoError(t, err)
			require.Len(t, entries, 2)
			assert.Equal(t, "file0", entries[0].Remote())
			assert.Equal(t, "team", entries[1].Remote())
			assert.Implements(t, (*fs.Directory)(nil), entries[1])
			children, err := tc.remote.List(ctx, "team")
			require.NoError(t, err)
			assert.Empty(t, children)
			src := entries[0].(fs.Object)
			assert.Same(t, tc.remote, src.Fs())
			_, err = tc.remote.NewObject(ctx, "missing")
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
			features := tc.remote.Features()
			usage, err := features.About(ctx)
			require.NoError(t, err)
			assert.Equal(t, int64(80), *usage.Free)
			dst, err := features.Copy(ctx, src, "copy")
			require.NoError(t, err)
			assert.Same(t, tc.remote, dst.Fs())
			assert.ErrorIs(t, features.DirMove(ctx, tc.remote, "source", "copy"), fs.ErrorDirExists)
			link, err := features.PublicLink(ctx, "copy", fs.DurationOff, false)
			require.NoError(t, err)
			assert.Equal(t, "https://cloud.mail.ru/public/example", link)
			if tc.version == "v2" {
				_, err = features.PublicLink(ctx, "copy", fs.DurationOff, true)
				assert.Error(t, err)
			}
			require.NoError(t, dst.Remove(ctx))
			require.NoError(t, features.CleanUp(ctx))
		})
	}
}

func TestPutByHashModTime(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte{0})
	}))
	defer server.Close()
	f := &Fs{
		srv:        rest.NewClient(server.Client()),
		source:     oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"}),
		pacer:      fs.NewPacer(ctx, pacer.NewDefault()),
		metaURL:    server.URL,
		metaExpiry: time.Now().Add(time.Hour),
	}
	o := &Object{fs: f, remote: "file", hasMetaData: true}
	mtime := time.Unix(1600000000, 123456789)
	info := object.NewStaticObjectInfo(o.remote, mtime, 100, true, nil, nil)
	require.True(t, o.putByHash(ctx, make([]byte, mrhash.Size), info, "test"))
	assert.Equal(t, mtime.Truncate(time.Second), o.ModTime(ctx))
}
