package gitannex

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAsyncMalformedJobTags(t *testing.T) {
	for _, test := range []struct{ name, request, err string }{
		{"MissingTag", "GETCOST", "expected job tag"},
		{"MissingNumber", "J", "invalid job tag"},
		{"EmptyNumber", "J  GETCOST", "invalid job tag"},
		{"Negative", "J -1 GETCOST", "invalid job number"},
		{"Nonnumeric", "J one GETCOST", "invalid job number"},
		{"Overflow", "J 18446744073709551616 GETCOST", "invalid job number"},
		{"MissingCommand", "J 1", "missing command"},
		{"TaggedError", "J 1 ERROR cannot continue", "ERROR must not have a job tag"},
		{"TaggedVersion", "J 1 VERSION 1", "VERSION must not have a job tag"},
		{"TaggedExtensions", "J 1 EXTENSIONS ASYNC", "EXTENSIONS must not have a job tag"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := makeTestState(t)
			h.readLineTimeout = 3 * time.Second
			startAsyncTestServer(t, h)
			h.requireWriteLine(test.request)
			require.ErrorContains(t, h.waitServer(), test.err)
		})
	}
}

func TestAsyncUnexpectedValue(t *testing.T) {
	for _, state := range []string{"UnknownJob", "IdleJob", "Duplicate"} {
		t.Run(state, func(t *testing.T) {
			h, _ := newAsyncTestState(t, layoutModeMixed)
			startAsyncTestServer(t, h)
			switch state {
			case "IdleJob":
				h.requireWriteLine("J 1 GETCOST")
				h.requireReadLineExact("J 1 COST 200")
			case "Duplicate":
				h.requireWriteLine("J 1 CHECKPRESENT missing")
				h.requireReadLineExact("J 1 DIRHASH missing")
				h.requireWriteLine("J 1 VALUE ab/cd/")
				h.requireReadLineExact("J 1 CHECKPRESENT-FAILURE missing")
			}
			h.requireWriteLine("J 1 VALUE ab/cd/")
			require.ErrorContains(t, h.waitServer(), "unexpected VALUE")
		})
	}
}

func TestAsyncStopDuringConfig(t *testing.T) {
	failure := errors.New("protocol reader failed")
	for _, stop := range []string{"EOF", "GlobalError", "ReadFailure"} {
		t.Run(stop, func(t *testing.T) {
			h := makeTestState(t)
			h.readLineTimeout = 3 * time.Second
			startAsyncTestServer(t, h)
			h.requireWriteLine("J 1 PREPARE")
			h.requireReadLineExact("J 1 GETCONFIG rcloneremotename")
			h.requireWriteLine("J 2 PREPARE")
			switch stop {
			case "EOF":
				require.NoError(t, h.mockStdinW.Close())
				require.NoError(t, h.waitServer())
			case "GlobalError":
				h.requireWriteLine("ERROR configuration canceled")
				require.ErrorContains(t, h.waitServer(), "configuration canceled")
			case "ReadFailure":
				require.NoError(t, h.mockStdinW.CloseWithError(failure))
				err := h.waitServer()
				require.ErrorIs(t, err, failure)
				require.ErrorContains(t, err, "error receiving message")
			}
			require.False(t, h.server.configsDone)
		})
	}
}

func TestAsyncGlobalErrorCancelsBackend(t *testing.T) {
	h, remote := newAsyncTestState(t, layoutModeNodir)
	backend := blockAsyncStore(t, h, remote)
	file := writeAsyncTestFile(t, "cancel this transfer")
	startAsyncTestServer(t, h)
	h.requireWriteLine("J 1 TRANSFER STORE keyA " + file)
	requireAsyncSignal(t, backend.entered, "transfer did not enter backend Put")
	h.requireWriteLine("ERROR transfer canceled")
	require.ErrorContains(t, h.waitServer(), "transfer canceled")
	requireAsyncSignal(t, backend.returned, "backend Put did not observe cancellation")
}

func TestAsyncQueryWriteFailure(t *testing.T) {
	failure := errors.New("protocol writer failed")
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"Error", failure, failure},
		{"EOF", io.EOF, io.EOF},
		{"ShortWrite", nil, io.ErrShortWrite},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := makeTestState(t)
			h.readLineTimeout = 3 * time.Second
			h.server.session.writer = queryPeer(func(data []byte) (int, error) {
				if strings.Contains(string(data), " GETCONFIG ") {
					return 0, test.err
				}
				return h.mockStdoutW.Write(data)
			})
			startAsyncTestServer(t, h)
			h.requireWriteLine("J 1 PREPARE")
			err := h.waitServer()
			require.ErrorIs(t, err, test.want)
			require.ErrorContains(t, err, "error sending message")
		})
	}
}
