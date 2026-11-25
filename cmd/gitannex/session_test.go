package gitannex

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSerialProtocol(t *testing.T) {
	for _, test := range []struct {
		name, input, output, err string
	}{
		{"ExtensionsBeforePrepare", "EXTENSIONS INFO ASYNC\nGETCOST\nGETAVAILABILITY\n", "VERSION 1\nEXTENSIONS\nCOST 200\nAVAILABILITY GLOBAL\n", ""},
		{"GlobalError", "ERROR cannot continue with file name\nGETCOST\n", "VERSION 1\n", "received error message from git-annex: cannot continue with file name"},
		{"IncompleteRequest", "GETCOST", "VERSION 1\n", `error receiving message: expected message to end with newline: "GETCOST"`},
		{"EmptyRequest", "\n", "VERSION 1\n", "failed to parse command"},
		{"UnexpectedRequest", "FUTURECOMMAND some arguments\n", "VERSION 1\n", "received unexpected message from git-annex: some arguments"},
		{"BadConfig", "PREPARE\nERROR config failed\n", "VERSION 1\nGETCONFIG rcloneremotename\nPREPARE-FAILURE Error getting configs\n", "error getting configs: failed to parse config value: ERROR config failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			s := server{session: newSession(strings.NewReader(test.input), &output)}
			err := s.run()
			if test.err == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.err)
			}
			require.Equal(t, test.output, output.String())
		})
	}
}

// Consecutive queries must consume exactly one reply each, preserving spaces
// and empty config values while parsing only the first word of a dirhash.
func TestSessionQueries(t *testing.T) {
	var output bytes.Buffer
	s := newSession(strings.NewReader("VALUE  path with spaces \r\nVALUE\nVALUE ab/cd/ ignored\nVALUE ef/gh/\n"), &output)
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
	var output bytes.Buffer
	s := server{session: newSession(strings.NewReader(
		"PREPARE\nVALUE\nVALUE :local:\nVALUE  prefix with spaces \nVALUE\nVALUE\nPREPARE\nGETCOST\n"), &output)}
	require.NoError(t, s.run())
	require.Equal(t, "VERSION 1\nGETCONFIG rcloneremotename\nGETCONFIG target\n"+
		"GETCONFIG rcloneprefix\nGETCONFIG rclonelayout\nGETCONFIG rclone_layout\n"+
		"PREPARE-SUCCESS\nPREPARE-SUCCESS\nCOST 200\n", output.String())
	require.Equal(t, ":local:", s.configRcloneRemoteName)
	require.Equal(t, " prefix with spaces ", s.configPrefix)
	require.Equal(t, "nodir", s.configRcloneLayout)
	require.True(t, s.configsDone)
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
				s := newSession(strings.NewReader(test.reply), io.Discard)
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
	require.NoError(t, err)
	require.Nil(t, message)
	require.PanicsWithValue(t, failure, func() { s.sendMsg("VERSION 1") })
}
