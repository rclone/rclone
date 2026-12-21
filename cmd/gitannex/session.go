package gitannex

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
)

const shutdownGrace = 5 * time.Second

var errCleanupTimeout = errors.New("gitannex cleanup timed out; resources may still be active")

type sessionState uint8

const (
	sessionRunning sessionState = iota
	sessionStopping
	sessionEnded
)

type outputMessage struct {
	text  string
	done  chan struct{}
	begin func()
}

// session owns the protocol streams and every goroutine it starts.
// Options and streams must be configured before the first operation.
type session struct {
	reader        *bufio.Reader
	input         io.Reader
	writer        io.Writer
	debugWriter   io.Writer
	ctx           context.Context
	cancel        context.CancelCauseFunc
	mu            sync.Mutex
	state         sessionState
	deadline      time.Time
	timedOut      bool
	cleanupErr    error
	stopping      chan struct{}
	done          chan struct{}
	tasks         sync.WaitGroup
	shutdownGrace time.Duration
	reportErrors  bool

	incoming      []*messageParser
	inputWake     chan struct{}
	jobs          map[string]*job
	output        chan outputMessage
	writerStarted bool
	writerDone    chan struct{}
	writing       bool
	outputBroken  bool
	debug         chan string
	debugStarted  bool
	async         bool // Only the input dispatcher reads or changes negotiation state.
	verbose       bool
}

func newSession(reader io.Reader, writer io.Writer) *session {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &session{
		reader: bufio.NewReader(reader), input: reader, writer: writer, debugWriter: os.Stderr,
		ctx: ctx, cancel: cancel, shutdownGrace: shutdownGrace,
		stopping: make(chan struct{}), done: make(chan struct{}),
		inputWake: make(chan struct{}, 1), jobs: make(map[string]*job),
		output: make(chan outputMessage), writerDone: make(chan struct{}), debug: make(chan string, 16),
	}
}

func newStdioSession() *session {
	return newSession(os.Stdin, os.Stdout)
}

// stop publishes the first cause without calling any external I/O method.
func (s *session) stop(err error) {
	s.mu.Lock()
	if s.state != sessionRunning {
		s.mu.Unlock()
		return
	}
	s.state = sessionStopping
	s.deadline = time.Now().Add(s.shutdownGrace)
	// Abandon an in-flight line: appending ERROR could corrupt the protocol.
	if s.writing || sameStream(s.input, s.writer) || (s.debugStarted && sameStream(s.debugWriter, s.writer)) {
		s.outputBroken = true
	}
	s.cancel(err)
	close(s.stopping)
	s.mu.Unlock()
	go s.shutdown()
}

func (s *session) startWriter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != sessionRunning {
		return false
	}
	if !s.writerStarted {
		s.writerStarted = true
		s.tasks.Add(1)
		go s.writeLoop()
	}
	return true
}

// sendMsg waits for the complete line to be written, or for cancellation.
func (s *session) sendMsg(msg string) {
	s.send(msg, nil)
}

func (s *session) send(msg string, begin func()) {
	if !s.startWriter() {
		return
	}
	message := outputMessage{text: msg + "\n", done: make(chan struct{}), begin: begin}
	select {
	case s.output <- message:
	case <-s.ctx.Done():
		return
	}
	select {
	case <-message.done:
	case <-s.ctx.Done():
	}
}

func (s *session) writeLoop() {
	defer s.tasks.Done()
	defer close(s.writerDone)
	for {
		select {
		case <-s.ctx.Done():
			s.writeFinalError()
			return
		case message := <-s.output:
			s.mu.Lock()
			if s.state != sessionRunning {
				s.mu.Unlock()
				close(message.done)
				continue
			}
			s.writing = true
			if message.begin != nil {
				message.begin()
			}
			s.mu.Unlock()
			err := s.writeLine(message.text)
			s.mu.Lock()
			s.writing = false
			if err != nil {
				s.outputBroken = true
			}
			s.mu.Unlock()
			if err != nil {
				s.stop(err)
			}
			close(message.done)
		}
	}
}

func (s *session) writeLine(line string) error {
	n, err := io.WriteString(s.writer, line)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("error sending message: %w", err)
	}
	s.debugMsg("server sent %q\n", line)
	return nil
}

// writeFinalError is called only by the output owner, after ordinary writes.
func (s *session) writeFinalError() {
	s.mu.Lock()
	usable := s.reportErrors && !s.outputBroken
	s.mu.Unlock()
	cause := context.Cause(s.ctx)
	if !usable || cause == io.EOF {
		return
	}
	if err := s.writeLine(fmt.Sprintf("ERROR %s\n", cause)); err != nil {
		s.mu.Lock()
		s.outputBroken = true
		s.mu.Unlock()
	}
}

// debugMsg is best effort; a slow stderr must not stall protocol control.
func (s *session) debugMsg(format string, args ...any) {
	if !s.verbose {
		return
	}
	s.mu.Lock()
	if s.state != sessionRunning {
		s.mu.Unlock()
		return
	}
	if !s.debugStarted {
		s.debugStarted = true
		s.tasks.Add(1)
		go func() {
			defer s.tasks.Done()
			for {
				select {
				case <-s.ctx.Done():
					return
				case line := <-s.debug:
					if s.ctx.Err() != nil {
						return
					}
					if _, err := io.WriteString(s.debugWriter, line); err != nil {
						s.stop(fmt.Errorf("failed to write verbose message to stderr: %w", err))
						return
					}
				}
			}
		}()
	}
	select {
	case s.debug <- fmt.Sprintf(format, args...):
	default:
	}
	s.mu.Unlock()
}

func (s *session) getMsg() (*messageParser, error) {
	msg, err := s.reader.ReadString('\n')
	if err != nil {
		if len(msg) == 0 {
			return nil, err
		}
		return nil, fmt.Errorf("expected message to end with newline: %q", msg)
	}
	s.debugMsg("server received %q\n", msg)
	return &messageParser{msg}, nil
}

func (s *session) startReader() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != sessionRunning {
		return
	}
	s.tasks.Add(1)
	go func() {
		defer s.tasks.Done()
		for {
			message, err := s.getMsg()
			if err != nil {
				if err == io.EOF {
					s.stop(io.EOF)
				} else {
					s.stop(fmt.Errorf("error receiving message: %w", err))
				}
				return
			}
			header := *message
			command, _ := header.nextSpaceDelimitedParameter()
			if command == "ERROR" {
				s.stop(fmt.Errorf("received error message from git-annex: %s", header.finalParameter()))
				return
			}
			s.mu.Lock()
			if s.state != sessionRunning {
				s.mu.Unlock()
				return
			}
			s.incoming = append(s.incoming, message)
			s.mu.Unlock()
			select {
			case s.inputWake <- struct{}{}:
			default:
			}
		}
	}()
}

func (s *session) nextMessage() *messageParser {
	for {
		s.mu.Lock()
		if s.state != sessionRunning {
			s.mu.Unlock()
			return nil
		}
		if len(s.incoming) != 0 {
			message := s.incoming[0]
			s.incoming[0] = nil
			s.incoming = s.incoming[1:]
			s.mu.Unlock()
			return message
		}
		s.mu.Unlock()
		select {
		case <-s.inputWake:
		case <-s.ctx.Done():
			return nil
		}
	}
}

func sameStream(a, b any) bool {
	t := reflect.TypeOf(a)
	return t != nil && t.Comparable() && a == b
}

// ownedStream interrupts each owned stream once, including shared duplex streams.
// Deadline methods and Close run independently: any of them may itself block.
type ownedStream struct {
	value any
	once  sync.Once
	done  chan struct{}
	err   error
}

func (stream *ownedStream) interrupt() {
	stream.once.Do(func() {
		go func() {
			var calls sync.WaitGroup
			start := func(call func()) {
				calls.Add(1)
				go func() { defer calls.Done(); call() }()
			}
			if deadline, ok := stream.value.(interface{ SetReadDeadline(time.Time) error }); ok {
				start(func() { _ = deadline.SetReadDeadline(time.Now()) })
			}
			if deadline, ok := stream.value.(interface{ SetWriteDeadline(time.Time) error }); ok {
				start(func() { _ = deadline.SetWriteDeadline(time.Now()) })
			}
			if closer, ok := stream.value.(io.Closer); ok {
				start(func() { stream.err = closer.Close() })
			}
			calls.Wait()
			close(stream.done)
		}()
	})
}

func (s *session) shutdown() {
	s.mu.Lock()
	s.incoming = nil
	jobs := make([]*job, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	writerStarted, broken, debugStarted := s.writerStarted, s.outputBroken, s.debugStarted
	deadline := s.deadline
	s.mu.Unlock()
	for _, j := range jobs {
		j.discard()
	}
	var streams []*ownedStream
	own := func(value any) *ownedStream {
		for _, stream := range streams {
			if sameStream(stream.value, value) {
				return stream
			}
		}
		stream := &ownedStream{value: value, done: make(chan struct{})}
		streams = append(streams, stream)
		return stream
	}
	input, output := own(s.input), own(s.writer)
	input.interrupt()
	if debugStarted {
		own(s.debugWriter).interrupt()
	}
	if writerStarted && !broken {
		// Leave time to close and join after a best-effort final diagnostic.
		allowance := min(100*time.Millisecond, max(time.Until(deadline)/2, 0))
		timer := time.NewTimer(allowance)
		select {
		case <-s.writerDone:
		case <-timer.C:
		}
		timer.Stop()
	}
	output.interrupt()
	s.tasks.Wait()
	var closeErrors []error
	for _, stream := range streams {
		<-stream.done
		if stream.err != nil {
			closeErrors = append(closeErrors, fmt.Errorf("error closing protocol stream: %w", stream.err))
		}
	}
	s.mu.Lock()
	s.cleanupErr = errors.Join(closeErrors...)
	s.timedOut = s.timedOut || time.Now().After(s.deadline)
	s.state = sessionEnded
	close(s.done)
	s.mu.Unlock()
}

func (s *session) wait() error {
	<-s.stopping
	s.mu.Lock()
	deadline := s.deadline
	s.mu.Unlock()
	timer := time.NewTimer(max(time.Until(deadline), 0))
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		s.mu.Lock()
		s.timedOut = s.timedOut || s.state != sessionEnded
		s.mu.Unlock()
	}
	s.mu.Lock()
	timedOut, cleanupErr := s.timedOut, s.cleanupErr
	s.mu.Unlock()
	if timedOut {
		return fmt.Errorf("%w (first cause: %w)", errCleanupTimeout, context.Cause(s.ctx))
	}
	if cleanupErr != nil {
		return errors.Join(context.Cause(s.ctx), cleanupErr)
	}
	if cause := context.Cause(s.ctx); cause != io.EOF {
		return cause
	}
	return nil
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
