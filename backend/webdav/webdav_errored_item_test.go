package webdav_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestErroredItemIsNotMissing checks that an item the server reports with an
// error status is not silently dropped from a listing. Dropping it makes
// `rclone sync` delete the copy at the destination. ownCloud Infinite Scale
// answers 425 TOO EARLY for files still in post-processing.
// See https://github.com/rclone/rclone/issues/10862
func TestErroredItemIsNotMissing(t *testing.T) {
	item := func(href, prop, status string) string {
		return `<D:response><D:href>` + href + `</D:href><D:propstat><D:prop>` + prop +
			`</D:prop><D:status>HTTP/1.1 ` + status + `</D:status></D:propstat></D:response>`
	}
	const dir = `<D:resourcetype><D:collection/></D:resourcetype>`
	listing := item("/docs/", dir, "200 OK") +
		item("/docs/a.txt", `<D:getcontentlength>6</D:getcontentlength><D:resourcetype/>`, "200 OK") +
		item("/docs/c.txt", `<D:getcontentlength/><D:resourcetype/>`, "425 TOO EARLY")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "PROPFIND", r.Method)
		body := `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">` + listing + `</D:multistatus>`
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		_, err := fmt.Fprint(w, body)
		require.NoError(t, err)
	}))
	defer ts.Close()

	configfile.Install()
	m := configmap.Simple{
		"type": "webdav",
		"url":  ts.URL,
	}
	ctx := context.Background()

	f, err := webdav.NewFs(ctx, "TestWebDAV", "", m)
	require.NoError(t, err)

	_, err = f.List(ctx, "")
	assert.Error(t, err, "an item with an error status must not be treated as missing")
	assert.Contains(t, err.Error(), "425")
}
