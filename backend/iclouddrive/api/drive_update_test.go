package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateFileTimes(t *testing.T) {
	c, err := New("user@example.com", "", "", "", nil, nil, "test", "")
	require.NoError(t, err)
	c.Session.AccountInfo.Webservices = map[string]*webService{WsDocs: {URL: "https://docws.example.com"}, WsDrive: {URL: "https://drivews.example.com"}}
	var sent map[string]any
	c.Session.srv = rest.NewClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, json.NewDecoder(req.Body).Decode(&sent))
		body := `{"status":{"status_code":0},"results":[{"document":{"document_id":"DOC","name":"f","type":"FILE"}}]}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})})
	d, err := c.DriveService()
	require.NoError(t, err)

	btime := time.Date(2019, 5, 6, 7, 8, 9, 0, time.UTC)
	mtime := time.Date(2021, 10, 11, 12, 13, 14, 0, time.UTC)
	r := NewUpdateFileInfo()
	r.Btime = btime.UnixMilli()
	r.Mtime = mtime.UnixMilli()
	item, _, err := d.UpdateFile(context.Background(), &r, defaultZone)
	require.NoError(t, err)

	assert.Equal(t, float64(btime.UnixMilli()), sent["btime"])
	assert.Equal(t, float64(mtime.UnixMilli()), sent["mtime"])
	assert.True(t, btime.Equal(item.DateCreated), "DateCreated = %v", item.DateCreated)
	assert.True(t, mtime.Equal(item.DateModified), "DateModified = %v", item.DateModified)
}
