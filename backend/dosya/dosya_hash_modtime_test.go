package dosya

import (
	"testing"
	"time"

	"github.com/rclone/rclone/backend/dosya/api"
	"github.com/stretchr/testify/assert"
)

func TestFileFromUploadKeepsModTimeAndHash(t *testing.T) {
	resp := &api.UploadCompleteResponse{}
	resp.File.ID = "fil_1"
	resp.File.Name = "x.txt"
	resp.File.SizeBytes = 10
	resp.File.CreatedAt = 1_000
	resp.File.ContentHash = "deadbeef"

	mt := time.Date(2004, 3, 3, 4, 5, 6, 0, time.UTC)
	item := fileFromUpload(resp, fileTimes{modified: mt})
	assert.Equal(t, float64(mt.Unix()), item.UpdatedAt, "modtime is what we sent, not the create time")
	assert.Equal(t, "deadbeef", item.ContentHash)
	assert.Equal(t, float64(1_000), item.CreatedAt)

	// A zero modtime falls back to the create time.
	item = fileFromUpload(resp, fileTimes{})
	assert.Equal(t, float64(1_000), item.UpdatedAt)
}
