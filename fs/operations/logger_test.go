package operations_test

import (
	"testing"

	"github.com/rclone/rclone/fs/operations"
	"github.com/stretchr/testify/assert"
)

func TestDestAfterCSV(t *testing.T) {
	opt := operations.NewSyncLoggerOpt()
	opt.Csv = true
	opt.Format = "ps"
	opt.SetListFormat(t.Context(), nil)

	assert.Equal(t, `"a,b.txt",4`, opt.ListFormat.Format(&operations.ListJSONItem{Path: "a,b.txt", Size: 4}))
	assert.Equal(t, "c.txt,6", opt.ListFormat.Format(&operations.ListJSONItem{Path: "c.txt", Size: 6}))
}
