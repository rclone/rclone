package googlecloudstorage

import (
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"google.golang.org/api/storage/v1"
)

func TestSetMetaDataUseServerModTime(t *testing.T) {
	updated := time.Date(2021, 6, 7, 8, 9, 10, 0, time.UTC)
	mtime := time.Date(2019, 11, 12, 13, 14, 15, 0, time.UTC)

	for _, test := range []struct {
		name          string
		serverModTime bool
		metadata      map[string]string
		want          time.Time
	}{
		{"MetadataMtime", false, map[string]string{metaMtime: mtime.Format(timeFormat)}, mtime},
		{"ServerModTimeIgnoresMtime", true, map[string]string{metaMtime: mtime.Format(timeFormat)}, updated},
		{"ServerModTimeIgnoresGsutilMtime", true, map[string]string{metaMtimeGsutil: "1573564455"}, updated},
		{"ServerModTimeNoMetadata", true, nil, updated},
	} {
		t.Run(test.name, func(t *testing.T) {
			ci := &fs.ConfigInfo{UseServerModTime: test.serverModTime}
			o := &Object{fs: &Fs{ci: ci}}
			o.setMetaData(&storage.Object{
				Updated:  updated.Format(timeFormat),
				Metadata: test.metadata,
			})
			assert.True(t, test.want.Equal(o.modTime), "got %v want %v", o.modTime, test.want)
		})
	}
}
