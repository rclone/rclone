package gitannex

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// session owns the protocol streams and cancellation shared by all jobs.
type session struct {
	reader   *bufio.Reader
	input    io.Closer
	writer   io.Writer
	outputMu sync.Mutex
	ctx      context.Context
	cancel   context.CancelCauseFunc
	stopOnce sync.Once
	async    bool // Only the input dispatcher reads or changes negotiation state.
	verbose  bool
}

func newSession(reader io.Reader, writer io.Writer) *session {
	ctx, cancel := context.WithCancelCause(context.Background())
	input, _ := reader.(io.Closer)
	return &session{reader: bufio.NewReader(reader), input: input, writer: writer, ctx: ctx, cancel: cancel}
}

func newStdioSession() *session {
	return newSession(os.Stdin, os.Stdout)
}

// stop wakes query waiters and interrupts reads when the input supports Close.
// Cancellation alone cannot interrupt an arbitrary Reader or Writer.
func (s *session) stop(err error) {
	s.stopOnce.Do(func() {
		s.cancel(err)
		if s.input != nil {
			_ = s.input.Close()
		}
	})
}

func (s *session) sendMsg(msg string) {
	s.outputMu.Lock()
	defer s.outputMu.Unlock()
	// A final global diagnostic may still be sent by the command after run.
	if s.ctx.Err() != nil && !strings.HasPrefix(msg, "ERROR ") {
		return
	}
	msg += "\n"
	n, err := io.WriteString(s.writer, msg)
	if err == nil && n != len(msg) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.stop(fmt.Errorf("error sending message: %w", err))
		return
	}
	if s.verbose {
		if _, err := fmt.Fprintf(os.Stderr, "server sent %q\n", msg); err != nil {
			s.stop(fmt.Errorf("failed to write verbose message to stderr: %w", err))
		}
	}
}

func (s *session) getMsg() (*messageParser, error) {
	msg, err := s.reader.ReadString('\n')
	if err != nil {
		if len(msg) == 0 {
			return nil, err
		}
		return nil, fmt.Errorf("expected message to end with newline: %q", msg)
	}
	if s.verbose {
		if _, err := fmt.Fprintf(os.Stderr, "server received %q\n", msg); err != nil {
			return nil, fmt.Errorf("failed to write verbose message to stderr: %w", err)
		}
	}
	return &messageParser{msg}, nil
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
