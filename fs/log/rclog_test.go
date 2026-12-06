package log

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRcLog(t *testing.T) {
	call := rc.Calls.Get("core/log")
	require.NotNil(t, call)
	out, err := call.Fn(context.Background(), rc.Params{})
	require.NoError(t, err)
	since := out["next"].(int64)
	fs.Errorf(nil, "hello from the ring")
	out, err = call.Fn(context.Background(), rc.Params{"since": since})
	require.NoError(t, err)
	lines := out["lines"].([]logLine)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0].Text, "hello from the ring")
	assert.Equal(t, "ERROR", lines[0].Level)
	assert.Equal(t, since+1, lines[0].Seq)
	assert.Equal(t, false, out["dropped"])

	// overflow the ring and check dropped is reported
	for range logRingSize + 10 {
		fs.Errorf(nil, "filler")
	}
	out, err = call.Fn(context.Background(), rc.Params{"since": since})
	require.NoError(t, err)
	assert.Equal(t, true, out["dropped"])
	assert.Len(t, out["lines"].([]logLine), logRingSize)
}
