package iclouddrive

import (
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBtimeFromMetadata(t *testing.T) {
	def := time.Date(2021, 10, 11, 12, 13, 14, 0, time.UTC)

	got, err := btimeFromMetadata(nil, def)
	require.NoError(t, err)
	assert.Equal(t, def, got)

	got, err = btimeFromMetadata(fs.Metadata{"mtime": "2000-01-01T00:00:00Z"}, def)
	require.NoError(t, err)
	assert.Equal(t, def, got)

	got, err = btimeFromMetadata(fs.Metadata{"btime": "2019-05-06T07:08:09.5Z"}, def)
	require.NoError(t, err)
	assert.True(t, time.Date(2019, 5, 6, 7, 8, 9, 500000000, time.UTC).Equal(got))

	_, err = btimeFromMetadata(fs.Metadata{"btime": "yesterday"}, def)
	assert.Error(t, err)
}
