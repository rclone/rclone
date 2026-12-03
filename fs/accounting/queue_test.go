package accounting

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs/rc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRcQueued(t *testing.T) {
	ctx := context.Background()
	call := rc.Calls.Get("core/queued")
	require.NotNil(t, call)
	queued := func(in rc.Params) []QueuedTransfer {
		out, err := call.Fn(ctx, in)
		require.NoError(t, err)
		return out["queued"].([]QueuedTransfer)
	}

	group := t.Name()
	remove := StatsGroup(ctx, group).AddQueue(func() []QueuedTransfer {
		return []QueuedTransfer{{Name: "dir/file.txt", Size: 5, SrcFs: "src:", DstFs: "dst:"}}
	})
	defer groups.delete(group)
	removeGlobal := GlobalStats().AddQueue(func() []QueuedTransfer {
		return []QueuedTransfer{{Name: "global.txt", Size: 1}}
	})
	defer removeGlobal()

	want := QueuedTransfer{Name: "dir/file.txt", Size: 5, Group: group, SrcFs: "src:", DstFs: "dst:"}
	wantGlobal := QueuedTransfer{Name: "global.txt", Size: 1, Group: globalStats}

	assert.Equal(t, []QueuedTransfer{want}, queued(rc.Params{"group": group}))
	assert.Equal(t, []QueuedTransfer{wantGlobal, want}, queued(rc.Params{}))
	assert.Empty(t, queued(rc.Params{"group": "no such group"}))
	assert.Nil(t, groups.get("no such group"))

	remove()
	assert.Equal(t, []QueuedTransfer{wantGlobal}, queued(rc.Params{}))
}
