//go:build !plan9 && !solaris && !js

package oracleobjectstorage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ncw/swift/v2"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type directoryMarkerHarness struct {
	f              *Fs
	heads, puts    int
	markerPut      http.Header
	implicitMarker bool
}

func newDirectoryMarkerHarness(t *testing.T, enabled bool) (context.Context, *directoryMarkerHarness) {
	t.Helper()
	h := &directoryMarkerHarness{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/o/directory/"):
			h.heads++
			if h.implicitMarker && h.markerPut == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "0")
			w.Header().Set("ETag", "marker-etag")
			w.Header().Set("opc-meta-potato", "jersey")
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			mtime := h.markerPut.Get("opc-meta-mtime")
			if mtime == "" {
				mtime = "987654321"
			}
			w.Header().Set("opc-meta-mtime", mtime)
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/o/missing/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/o") && h.implicitMarker:
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("prefix") {
			case "":
				_, _ = io.WriteString(w, `{"prefixes":["directory/"],"objects":[]}`)
			case "directory/":
				_, _ = io.WriteString(w, `{"prefixes":[],"objects":[{"name":"directory/file","size":1}]}`)
			default:
				_, _ = io.WriteString(w, `{"prefixes":[],"objects":[]}`)
			}
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/o/directory/"):
			h.puts++
			h.markerPut = r.Header.Clone()
			_, _ = io.Copy(io.Discard, r.Body)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)

	ctx, _ := fs.AddConfig(context.Background())
	config := configmap.Simple{
		"provider":        noAuth,
		"namespace":       "namespace",
		"endpoint":        server.URL,
		"upload_cutoff":   defaultUploadCutoff.String(),
		"chunk_size":      minChunkSize.String(),
		"no_check_bucket": "true",
	}
	if enabled {
		config["directory_markers"] = "true"
	}
	f, err := NewFs(ctx, "TestOOSDirectoryMarkers", "bucket", config)
	require.NoError(t, err)
	h.f = f.(*Fs)
	return ctx, h
}

func TestDirectoryMarkerModTime(t *testing.T) {
	ctx, h := newDirectoryMarkerHarness(t, true)
	headsBefore := h.heads
	markerName := "directory/"
	markerSize := int64(0)
	dirEntry, err := h.f.itemToDirEntry(ctx, "directory", &objectstorage.ObjectSummary{
		Name: &markerName,
		Size: &markerSize,
	}, true)
	require.NoError(t, err)
	require.IsType(t, &markerDirectory{}, dirEntry)
	assert.Equal(t, time.Unix(987654321, 0), dirEntry.ModTime(ctx))
	assert.Equal(t, headsBefore+1, h.heads, "read marker mtime from object metadata")
	assert.True(t, h.f.Features().CanHaveEmptyDirectories)
	assert.True(t, h.f.Features().WriteDirSetModTime)
	assert.NotNil(t, h.f.Features().DirSetModTime)

	fs.GetConfig(ctx).UseServerModTime = true
	serverTime := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)
	markerTime := common.SDKTime{Time: serverTime}
	markerEntry, err := h.f.itemToDirEntry(ctx, "directory", &objectstorage.ObjectSummary{
		Name:         &markerName,
		Size:         &markerSize,
		TimeModified: &markerTime,
	}, true)
	require.NoError(t, err)
	assert.Equal(t, serverTime, markerEntry.ModTime(ctx))
	assert.Equal(t, headsBefore+1, h.heads, "server modtime avoids a metadata HEAD")
}

func TestSetDirectoryMarkerModTime(t *testing.T) {
	ctx, h := newDirectoryMarkerHarness(t, true)
	modTime := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, h.f.Mkdir(ctx, "directory"))
	err := h.f.DirSetModTime(ctx, "directory", modTime)
	require.NoError(t, err)
	assert.Equal(t, 2, h.puts, "create and update the directory marker")
	assert.Equal(t, "marker-etag", h.markerPut.Get("If-Match"))
	assert.Equal(t, "jersey", h.markerPut.Get("opc-meta-potato"))
	assert.Equal(t, swift.TimeToFloatString(modTime), h.markerPut.Get("opc-meta-mtime"))
}

func TestImplicitDirectoryMarkerModTime(t *testing.T) {
	ctx, h := newDirectoryMarkerHarness(t, true)
	h.implicitMarker = true
	entries, err := h.f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	dir := entries[0]
	assert.Equal(t, "directory", dir.Remote())
	assert.Equal(t, time.Time(fs.GetConfig(ctx).DefaultTime), dir.ModTime(ctx))

	modTime := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, dir.(fs.SetModTimer).SetModTime(ctx, modTime))
	assert.True(t, modTime.Equal(dir.ModTime(ctx)))
	assert.Equal(t, "*", h.markerPut.Get("If-None-Match"))

	require.ErrorIs(t, h.f.DirSetModTime(ctx, "missing", modTime), fs.ErrorDirNotFound)
	assert.Equal(t, 1, h.puts)
}

func TestDirectoryModTimeFeaturesDisabledWithoutMarkers(t *testing.T) {
	_, h := newDirectoryMarkerHarness(t, false)
	assert.False(t, h.f.Features().CanHaveEmptyDirectories)
	assert.False(t, h.f.Features().WriteDirSetModTime)
	assert.Nil(t, h.f.Features().DirSetModTime)
}
