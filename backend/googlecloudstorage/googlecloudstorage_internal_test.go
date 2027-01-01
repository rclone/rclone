package googlecloudstorage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/api/storage/v1"
)

func TestSetMetaDataModTimeFallback(t *testing.T) {
	created := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := time.Date(2021, 6, 7, 8, 9, 10, 0, time.UTC)
	mtime := time.Date(2019, 11, 12, 13, 14, 15, 0, time.UTC)

	for _, test := range []struct {
		name            string
		useCreationTime bool
		metadata        map[string]string
		want            time.Time
	}{
		{"Updated", false, nil, updated},
		{"Created", true, nil, created},
		{"MetadataPreferred", true, map[string]string{metaMtime: mtime.Format(timeFormat)}, mtime},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := &Object{fs: &Fs{opt: Options{UseCreationTime: test.useCreationTime}}}
			o.setMetaData(&storage.Object{
				TimeCreated: created.Format(timeFormat),
				Updated:     updated.Format(timeFormat),
				Metadata:    test.metadata,
			})
			assert.True(t, test.want.Equal(o.modTime), "got %v want %v", o.modTime, test.want)
		})
	}
}
