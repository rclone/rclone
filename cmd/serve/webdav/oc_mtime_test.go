package webdav

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/cmd/serve/proxy"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type propfindMultistatus struct {
	Responses []struct {
		Propstats []struct {
			Prop struct {
				GetETag string `xml:"getetag"`
			} `xml:"prop"`
		} `xml:"propstat"`
	} `xml:"response"`
}

func extractPropfindETag(t *testing.T, body []byte) string {
	t.Helper()
	var ms propfindMultistatus
	require.NoError(t, xml.Unmarshal(body, &ms))
	require.NotEmpty(t, ms.Responses)
	for _, ps := range ms.Responses[0].Propstats {
		if ps.Prop.GetETag != "" {
			return ps.Prop.GetETag
		}
	}
	t.Fatalf("no getetag found in PROPFIND response: %s", string(body))
	return ""
}

func TestPutOCMtimeETag(t *testing.T) {
	testCases := []struct {
		name      string
		etagHash  string
		cacheMode vfscommon.CacheMode
	}{
		{
			name:      "default",
			etagHash:  "",
			cacheMode: vfscommon.CacheModeOff,
		},
		{
			name:      "etag_hash_md5",
			etagHash:  "md5",
			cacheMode: vfscommon.CacheModeOff,
		},
		{
			name:      "cache_mode_writes",
			etagHash:  "",
			cacheMode: vfscommon.CacheModeWrites,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cacheMode != vfscommon.CacheModeOff {
				oldCacheDir := config.GetCacheDir()
				require.NoError(t, config.SetCacheDir(t.TempDir()))
				t.Cleanup(func() {
					_ = config.SetCacheDir(oldCacheDir)
				})
			}
			ctx := context.Background()
			f, err := fs.NewFs(ctx, ":memory:webdav-oc-mtime-test-"+tc.name)
			require.NoError(t, err)

			opt := Opt
			opt.HTTP.ListenAddr = []string{}
			opt.EtagHash = tc.etagHash

			vfsOpt := vfscommon.Opt
			vfsOpt.CacheMode = tc.cacheMode

			w, err := newWebDAV(ctx, f, &opt, &vfsOpt, &proxy.Opt)
			require.NoError(t, err)
			defer w.provider.Shutdown()

			router := w.server.Router()

			doPut := func(path, body, ocMtime string) *httptest.ResponseRecorder {
				req := httptest.NewRequest("PUT", path, strings.NewReader(body))
				if ocMtime != "" {
					req.Header.Set("X-OC-MTime", ocMtime)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			doReq := func(method, path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, nil)
				if method == "PROPFIND" {
					req.Header.Set("Depth", "0")
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			// 1. PUT with X-OC-MTime should return the same ETag as subsequent HEAD/GET/PROPFIND.
			const mtime1 int64 = 1609459200 // 2021-01-01T00:00:00Z
			putRec := doPut("/test.txt", "hello webdav", strconv.FormatInt(mtime1, 10))
			require.Equal(t, http.StatusCreated, putRec.Code)
			putETag := putRec.Header().Get("ETag")
			require.NotEmpty(t, putETag)

			headRec := doReq("HEAD", "/test.txt")
			require.Equal(t, http.StatusOK, headRec.Code)
			assert.Equal(t, putETag, headRec.Header().Get("ETag"), "PUT ETag should match HEAD ETag")

			getRec := doReq("GET", "/test.txt")
			require.Equal(t, http.StatusOK, getRec.Code)
			assert.Equal(t, putETag, getRec.Header().Get("ETag"), "PUT ETag should match GET ETag")
			assert.Equal(t, "hello webdav", getRec.Body.String())

			propRec := doReq("PROPFIND", "/test.txt")
			require.Equal(t, http.StatusMultiStatus, propRec.Code)
			assert.Equal(t, putETag, extractPropfindETag(t, propRec.Body.Bytes()), "PUT ETag should match PROPFIND getetag")

			vfsInstance, err := w.getVFS(ctx)
			require.NoError(t, err)
			node, err := vfsInstance.Stat("test.txt")
			require.NoError(t, err)
			assert.True(t, node.ModTime().Equal(time.Unix(mtime1, 0)), "modtime got %v, want %v", node.ModTime(), time.Unix(mtime1, 0))

			// 2. Overwriting with a new X-OC-MTime should update both ModTime and ETag consistently.
			const mtime2 int64 = 1700000000
			putRec2 := doPut("/test.txt", "updated content", strconv.FormatInt(mtime2, 10))
			require.Equal(t, http.StatusCreated, putRec2.Code)
			putETag2 := putRec2.Header().Get("ETag")
			require.NotEmpty(t, putETag2)
			assert.NotEqual(t, putETag, putETag2)

			headRec2 := doReq("HEAD", "/test.txt")
			require.Equal(t, http.StatusOK, headRec2.Code)
			assert.Equal(t, putETag2, headRec2.Header().Get("ETag"), "overwrite PUT ETag should match HEAD ETag")

			propRec2 := doReq("PROPFIND", "/test.txt")
			require.Equal(t, http.StatusMultiStatus, propRec2.Code)
			assert.Equal(t, putETag2, extractPropfindETag(t, propRec2.Body.Bytes()), "overwrite PUT ETag should match PROPFIND getetag")

			node2, err := vfsInstance.Stat("test.txt")
			require.NoError(t, err)
			assert.True(t, node2.ModTime().Equal(time.Unix(mtime2, 0)), "modtime got %v, want %v", node2.ModTime(), time.Unix(mtime2, 0))

			// 3. PUT without X-OC-MTime should still return a non-empty, consistent ETag.
			putNoMtime := doPut("/no-mtime.txt", "plain", "")
			require.Equal(t, http.StatusCreated, putNoMtime.Code)
			putNoMtimeETag := putNoMtime.Header().Get("ETag")
			require.NotEmpty(t, putNoMtimeETag)
			headNoMtime := doReq("HEAD", "/no-mtime.txt")
			require.Equal(t, http.StatusOK, headNoMtime.Code)
			assert.Equal(t, putNoMtimeETag, headNoMtime.Header().Get("ETag"))

			// 4. PUT with invalid X-OC-MTime logs a parse error and ignores the header,
			// storing the file with its upload time while still returning a non-empty, consistent ETag.
			putBadMtime := doPut("/bad-mtime.txt", "invalid", "not-a-timestamp")
			require.Equal(t, http.StatusCreated, putBadMtime.Code)
			putBadMtimeETag := putBadMtime.Header().Get("ETag")
			require.NotEmpty(t, putBadMtimeETag)
			headBadMtime := doReq("HEAD", "/bad-mtime.txt")
			require.Equal(t, http.StatusOK, headBadMtime.Code)
			assert.Equal(t, putBadMtimeETag, headBadMtime.Header().Get("ETag"))
		})
	}
}
