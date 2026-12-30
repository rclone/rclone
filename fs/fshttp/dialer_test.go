package fshttp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewDialerMultipathTCP(t *testing.T) {
	// MultipathTCP reports the preference without checking OS support.
	for _, godebug := range []string{"multipathtcp=0", "multipathtcp=1"} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/enabled=%t", godebug, enabled), func(t *testing.T) {
				t.Setenv("GODEBUG", godebug)
				ctx, ci := fs.AddConfig(context.Background())
				ci.MPTCP = enabled
				assert.Equal(t, enabled, NewDialer(ctx).MultipathTCP())
			})
		}
	}
}

func TestDialerMultipathTCPFallback(t *testing.T) {
	t.Setenv("GODEBUG", "multipathtcp=0")
	lc := net.ListenConfig{}
	lc.SetMultipathTCP(false)
	listener, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "TCP fallback")
	}))
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	defer server.Close()

	ctx, ci := fs.AddConfig(context.Background())
	ci.MPTCP = true
	transport := NewTransport(ctx)
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "TCP fallback", string(body))
}
