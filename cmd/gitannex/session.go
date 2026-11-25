package gitannex

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// session exchanges line-delimited protocol messages with git-annex.
// Calls are sequential: a query consumes the next message as its reply.
type session struct {
	reader *bufio.Reader
	writer io.Writer

	// When true, print a transcript of messages sent and received to stderr.
	verbose bool
}

func newSession(reader io.Reader, writer io.Writer) *session {
	return &session{reader: bufio.NewReader(reader), writer: writer}
}

func newStdioSession() *session {
	return newSession(os.Stdin, os.Stdout)
}

func (s *session) sendMsg(msg string) {
	msg += "\n"
	if _, err := io.WriteString(s.writer, msg); err != nil {
		panic(err)
	}
	if s.verbose {
		_, err := os.Stderr.WriteString(fmt.Sprintf("server sent %q\n", msg))
		if err != nil {
			panic(fmt.Errorf("failed to write verbose message to stderr: %w", err))
		}
	}
}

func (s *session) getMsg() (*messageParser, error) {
	msg, err := s.reader.ReadString('\n')
	if err != nil {
		if len(msg) == 0 {
			// Git-annex closes stdin when it is done with us, so failing to
			// read a new line is not an error.
			return nil, nil
		}
		return nil, fmt.Errorf("expected message to end with newline: %q", msg)
	}
	if s.verbose {
		_, err := os.Stderr.WriteString(fmt.Sprintf("server received %q\n", msg))
		if err != nil {
			return nil, fmt.Errorf("failed to write verbose message to stderr: %w", err)
		}
	}
	return &messageParser{msg}, nil
}

// query sends a query and reads its reply before another request is handled.
func (s *session) query(msg string) (*messageParser, error) {
	s.sendMsg(msg)
	return s.getMsg()
}

func (s *session) queryConfig(name string) (string, error) {
	message, err := s.query(fmt.Sprintf("GETCONFIG %s", name))
	if err != nil {
		return "", err
	}
	valueKeyword, err := message.nextSpaceDelimitedParameter()
	if err != nil || valueKeyword != "VALUE" {
		return "", fmt.Errorf("failed to parse config value: %s %s", valueKeyword, message.line)
	}
	return message.finalParameter(), nil
}

func (s *session) queryDirhash(msg string) (string, error) {
	parser, err := s.query(msg)
	if err != nil {
		return "", err
	}
	keyword, err := parser.nextSpaceDelimitedParameter()
	if err != nil {
		return "", err
	}
	if keyword != "VALUE" {
		return "", fmt.Errorf("expected VALUE keyword, but got %q", keyword)
	}
	dirhash, err := parser.nextSpaceDelimitedParameter()
	if err != nil {
		return "", fmt.Errorf("failed to parse dirhash: %w", err)
	}
	return dirhash, nil
}

// messageParser helps parse messages we receive from git-annex into a sequence
// of parameters. Messages are not quite trivial to parse because they are
// separated by spaces, but the final parameter may itself contain spaces.
//
// This abstraction is necessary because simply splitting on space doesn't cut
// it. Also, we cannot know how many parameters to parse until we've parsed the
// first parameter.
type messageParser struct {
	line string
}

// nextSpaceDelimitedParameter consumes the next space-delimited parameter.
func (m *messageParser) nextSpaceDelimitedParameter() (string, error) {
	m.line = strings.TrimRight(m.line, "\r\n")
	if len(m.line) == 0 {
		return "", errors.New("nothing remains to parse")
	}

	before, after, found := strings.Cut(m.line, " ")
	if found {
		if len(before) == 0 {
			return "", fmt.Errorf("found an empty space-delimited parameter in line: %q", m.line)
		}
		m.line = after
		return before, nil
	}

	remaining := m.line
	m.line = ""
	return remaining, nil
}

// finalParameter consumes the final parameter, which may contain spaces.
func (m *messageParser) finalParameter() string {
	m.line = strings.TrimRight(m.line, "\r\n")
	if len(m.line) == 0 {
		return ""
	}

	param := m.line
	m.line = ""
	return param
}
