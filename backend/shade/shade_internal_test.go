package shade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRmdirListdirError(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/drive/fs/listdir") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"broken"`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/drive/fs/delete") {
			deleted.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx := context.Background()
	f := &Fs{
		srv:         rest.NewClient(server.Client()),
		endpoint:    server.URL,
		drive:       "drive",
		pacer:       fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(time.Millisecond), pacer.MaxSleep(time.Millisecond))),
		token:       "token",
		tokenExp:    time.Now().Add(time.Hour),
		createdDirs: make(map[string]bool),
	}
	err := f.Rmdir(ctx, "sub")
	require.Error(t, err)
	assert.False(t, deleted.Load(), "delete endpoint must not be called after listdir failure")
}
