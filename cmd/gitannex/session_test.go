package gitannex

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSerialProtocol(t *testing.T) {
	t.Run("ExtensionsBeforePrepare", func(t *testing.T) {
		h := makeTestState(t)
		h.startServer()
		h.requireReadLineExact("VERSION 1")
		h.requireWriteLine("EXTENSIONS INFO")
		h.requireReadLineExact("EXTENSIONS")
		h.requireWriteLine("GETCOST")
		h.requireReadLineExact("COST 200")
		h.requireWriteLine("GETAVAILABILITY")
		h.requireReadLineExact("AVAILABILITY GLOBAL")
		require.NoError(t, h.mockStdinW.Close())
		require.NoError(t, h.waitServer())
	})
	for _, test := range []struct{ name, request, err string }{
		{"GlobalError", "ERROR cannot continue with file name", "received error message from git-annex: cannot continue with file name"},
		{"EmptyRequest", "", "failed to parse command"},
		{"UnexpectedRequest", "FUTURECOMMAND some arguments", "received unexpected message from git-annex: some arguments"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := makeTestState(t)
			h.startServer()
			h.requireReadLineExact("VERSION 1")
			h.requireWriteLine(test.request)
			require.EqualError(t, h.waitServer(), test.err)
		})
	}
	t.Run("IncompleteRequest", func(t *testing.T) {
		h := makeTestState(t)
		h.startServer()
		h.requireReadLineExact("VERSION 1")
		_, err := io.WriteString(h.mockStdinW, "GETCOST")
		require.NoError(t, err)
		require.NoError(t, h.mockStdinW.Close())
		require.EqualError(t, h.waitServer(), `error receiving message: expected message to end with newline: "GETCOST"`)
	})
	t.Run("BadConfig", func(t *testing.T) {
		h := makeTestState(t)
		h.startServer()
		h.requireReadLineExact("VERSION 1")
		h.requireWriteLine("PREPARE")
		h.requireReadLineExact("GETCONFIG rcloneremotename")
		h.requireWriteLine("BOGUS config failed")
		h.requireReadLineExact("PREPARE-FAILURE Error getting configs")
		require.EqualError(t, h.waitServer(), "error getting configs: failed to parse config value: BOGUS config failed")
	})
}

// queryPeer replies during Write, before the sender can start waiting.
type queryPeer func([]byte) (int, error)

func (p queryPeer) Write(data []byte) (int, error) { return p(data) }

func newQueryTestJob(t *testing.T, replies string, output io.Writer) *job {
	s := newSession(strings.NewReader(replies), output)
	t.Cleanup(func() {
		s.stop(context.Canceled)
		require.NotErrorIs(t, s.wait(), errCleanupTimeout)
	})
	j := newJob(s, "", false)
	s.writer = queryPeer(func(data []byte) (int, error) {
		n, err := output.Write(data)
		if err != nil {
			return n, err
		}
		message, err := s.getMsg()
		if err != nil {
			s.stop(err)
		} else {
			require.True(t, j.deliver(message))
		}
		return n, nil
	})
	return j
}

// Consecutive queries must consume exactly one reply each, preserving spaces
// and empty config values while parsing only the first word of a dirhash.
func TestSessionQueries(t *testing.T) {
	var output bytes.Buffer
	s := newQueryTestJob(t, "VALUE  path with spaces \r\nVALUE\nVALUE ab/cd/ ignored\nVALUE ef/gh/\n", &output)
	value, err := s.queryConfig("rcloneprefix")
	require.NoError(t, err)
	require.Equal(t, " path with spaces ", value)
	value, err = s.queryConfig("rclonelayout")
	require.NoError(t, err)
	require.Empty(t, value)
	value, err = s.queryDirhash("DIRHASH key1")
	require.NoError(t, err)
	require.Equal(t, "ab/cd/", value)
	value, err = s.queryDirhash("DIRHASH-LOWER key2")
	require.NoError(t, err)
	require.Equal(t, "ef/gh/", value)
	require.Equal(t, "GETCONFIG rcloneprefix\nGETCONFIG rclonelayout\nDIRHASH key1\nDIRHASH-LOWER key2\n", output.String())
}

func TestSerialConfigQueries(t *testing.T) {
	h := makeTestState(t)
	h.startServer()
	h.requireReadLineExact("VERSION 1")
	h.requireWriteLine("PREPARE")
	for _, exchange := range [][2]string{
		{"rcloneremotename", ""}, {"target", ":local:"},
		{"rcloneprefix", " prefix with spaces "}, {"rclonelayout", ""}, {"rclone_layout", ""},
	} {
		h.requireReadLineExact("GETCONFIG " + exchange[0])
		h.requireWriteLine("VALUE " + exchange[1])
	}
	h.requireReadLineExact("PREPARE-SUCCESS")
	h.requireWriteLine("PREPARE")
	h.requireReadLineExact("PREPARE-SUCCESS")
	h.requireWriteLine("GETCOST")
	h.requireReadLineExact("COST 200")
	require.NoError(t, h.mockStdinW.Close())
	require.NoError(t, h.waitServer())
	require.Equal(t, ":local:", h.server.configRcloneRemoteName)
	require.Equal(t, " prefix with spaces ", h.server.configPrefix)
	require.Equal(t, "nodir", h.server.configRcloneLayout)
	require.True(t, h.server.configsDone)
}

func TestSessionQueryErrors(t *testing.T) {
	for _, test := range []struct {
		name, reply, configError, hashError string
	}{
		{"WrongKeyword", "ERROR details\n", "failed to parse config value: ERROR details", `expected VALUE keyword, but got "ERROR"`},
		{"BlankLine", "\n", "failed to parse config value:  ", "nothing remains to parse"},
		{"EmptyValue", "VALUE\n", "", "failed to parse dirhash: nothing remains to parse"},
		{"LeadingSpace", "VALUE  abc\n", "", `failed to parse dirhash: found an empty space-delimited parameter in line: " abc"`},
		{"PartialLine", "VALUE abc", `expected message to end with newline: "VALUE abc"`, `expected message to end with newline: "VALUE abc"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, config := range []bool{true, false} {
				s := newQueryTestJob(t, test.reply, io.Discard)
				var err error
				wantError := test.hashError
				if config {
					_, err = s.queryConfig("name")
					wantError = test.configError
				} else {
					_, err = s.queryDirhash("DIRHASH key")
				}
				if wantError == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, wantError)
				}
			}
		})
	}
}

type failingProtocolIO struct{ err error }

func (f failingProtocolIO) Read([]byte) (int, error)  { return 0, f.err }
func (f failingProtocolIO) Write([]byte) (int, error) { return 0, f.err }

func TestSessionIOErrors(t *testing.T) {
	failure := errors.New("protocol stream failed")
	s := newSession(failingProtocolIO{failure}, failingProtocolIO{failure})
	message, err := s.getMsg()
	require.ErrorIs(t, err, failure)
	require.Nil(t, message)
	s.sendMsg("VERSION 1")
	require.ErrorIs(t, context.Cause(s.ctx), failure)
	require.ErrorIs(t, s.wait(), failure)
}

func TestQueryEOF(t *testing.T) {
	j := newQueryTestJob(t, "", io.Discard)
	_, err := j.queryConfig("name")
	require.ErrorIs(t, err, io.EOF)
}
