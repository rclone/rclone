package gitannex

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAsyncNegotiationImmediateRequest(t *testing.T) {
	h := makeTestState(t)
	h.startServer()
	h.requireReadLineExact("VERSION 1")
	// The next request is already in the input buffer when negotiation ends.
	h.requireWriteLine("EXTENSIONS INFO ASYNC\nJ 1 GETCOST")
	h.requireReadLineExact("EXTENSIONS ASYNC")
	h.requireReadLineExact("J 1 COST 200")
	h.requireWriteLine("EXTENSIONS INFO")
	h.requireReadLineExact("EXTENSIONS ASYNC")
	h.requireWriteLine("J 2 GETAVAILABILITY")
	h.requireReadLineExact("J 2 AVAILABILITY GLOBAL")
	require.NoError(t, h.mockStdinW.Close())
	require.NoError(t, h.waitServer())
}
