package gitannex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// job serializes requests for one reusable protocol job number.
// Its queue is separate from the single outstanding query reply.
type job struct {
	session *session
	ctx     context.Context
	id      string
	async   bool
	mu      sync.Mutex
	queue   []*messageParser
	wake    chan struct{}
	pending chan *messageParser
}

func newJob(s *session, id string, async bool) *job {
	return &job{session: s, ctx: s.ctx, id: id, async: async, wake: make(chan struct{}, 1)}
}

func (j *job) sendMsg(msg string) {
	if j.async {
		msg = "J " + j.id + " " + msg
	}
	j.session.sendMsg(msg)
}

func (j *job) enqueue(message *messageParser) {
	j.mu.Lock()
	j.queue = append(j.queue, message)
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func (j *job) work(handle func(*job, *messageParser) error) {
	for {
		if j.ctx.Err() != nil {
			return
		}
		j.mu.Lock()
		var message *messageParser
		if len(j.queue) != 0 {
			message = j.queue[0]
			j.queue[0] = nil
			j.queue = j.queue[1:]
		}
		j.mu.Unlock()
		if message == nil {
			select {
			case <-j.wake:
			case <-j.ctx.Done():
				return
			}
			continue
		}
		if j.ctx.Err() != nil {
			return
		}
		if err := handle(j, message); err != nil {
			var operation *operationError
			if !j.async || !errors.As(err, &operation) {
				j.session.stop(err)
				return
			}
		}
	}
}

// deliver atomically removes the waiter before making its reply available.
func (j *job) deliver(message *messageParser) bool {
	j.mu.Lock()
	pending := j.pending
	j.pending = nil
	j.mu.Unlock()
	if pending == nil {
		return false
	}
	pending <- message
	return true
}

func (j *job) query(msg string) (*messageParser, error) {
	pending := make(chan *messageParser, 1)
	j.mu.Lock()
	if j.pending != nil {
		j.mu.Unlock()
		return nil, fmt.Errorf("job %s already has a pending query", j.id)
	}
	j.pending = pending
	j.mu.Unlock()
	defer func() {
		j.mu.Lock()
		if j.pending == pending {
			j.pending = nil
		}
		j.mu.Unlock()
	}()
	// Register before writing: git-annex can reply as soon as the line is sent.
	j.sendMsg(msg)
	select {
	case message := <-pending:
		if err := context.Cause(j.ctx); err != nil {
			return nil, err
		}
		return message, nil
	case <-j.ctx.Done():
		return nil, context.Cause(j.ctx)
	}
}

func (j *job) queryConfig(name string) (string, error) {
	message, err := j.query(fmt.Sprintf("GETCONFIG %s", name))
	if err != nil {
		return "", err
	}
	keyword, err := message.nextSpaceDelimitedParameter()
	if err != nil || keyword != "VALUE" {
		return "", fmt.Errorf("failed to parse config value: %s %s", keyword, message.line)
	}
	return message.finalParameter(), nil
}

func (j *job) queryDirhash(msg string) (string, error) {
	message, err := j.query(msg)
	if err != nil {
		return "", err
	}
	keyword, err := message.nextSpaceDelimitedParameter()
	if err != nil {
		return "", err
	}
	if keyword != "VALUE" {
		return "", fmt.Errorf("expected VALUE keyword, but got %q", keyword)
	}
	dirhash, err := message.nextSpaceDelimitedParameter()
	if err != nil {
		return "", fmt.Errorf("failed to parse dirhash: %w", err)
	}
	return dirhash, nil
}

func parseJobID(text string) (string, error) {
	for _, ch := range text {
		if ch < '0' || ch > '9' {
			return "", fmt.Errorf("invalid job number %q", text)
		}
	}
	id, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid job number %q: %w", text, err)
	}
	return strconv.FormatUint(id, 10), nil
}

func (s *session) run(handle func(*job, *messageParser) error, extensions func(*messageParser) bool) error {
	type incoming struct {
		message *messageParser
		err     error
	}
	input := make(chan incoming)
	readerDone := make(chan struct{})
	var workers sync.WaitGroup
	defer func() {
		s.stop(context.Canceled)
		<-readerDone
		workers.Wait()
	}()
	go func() {
		defer close(readerDone)
		for {
			message, err := s.getMsg()
			select {
			case input <- incoming{message, err}:
			case <-s.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	s.sendMsg("VERSION 1")
	jobs := make(map[string]*job)
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
		case next := <-input:
			if next.err != nil {
				if errors.Is(next.err, io.EOF) {
					s.stop(io.EOF)
				} else {
					s.stop(fmt.Errorf("error receiving message: %w", next.err))
				}
				continue
			}
			if err := s.dispatch(next.message, jobs, &workers, handle, extensions); err != nil {
				s.stop(err)
			}
		}
	}
	err := context.Cause(s.ctx)
	// Only clean input EOF is successful; wrapped write errors remain errors.
	if err == io.EOF {
		return nil
	}
	return err
}

func (s *session) dispatch(message *messageParser, jobs map[string]*job, workers *sync.WaitGroup, handle func(*job, *messageParser) error, extensions func(*messageParser) bool) error {
	header := *message
	command, err := header.nextSpaceDelimitedParameter()
	if err != nil {
		return errors.New("failed to parse command")
	}
	switch command {
	case "ERROR":
		return fmt.Errorf("received error message from git-annex: %s", header.finalParameter())
	case "EXTENSIONS":
		enable := extensions(&header) || s.async
		if enable {
			s.sendMsg("EXTENSIONS ASYNC")
		} else {
			s.sendMsg("EXTENSIONS")
		}
		if s.ctx.Err() == nil {
			s.async = enable
		}
		return nil
	}
	id := ""
	if s.async {
		if command != "J" {
			return fmt.Errorf("expected job tag, got %q", command)
		}
		number, err := header.nextSpaceDelimitedParameter()
		if err != nil {
			return fmt.Errorf("invalid job tag: %w", err)
		}
		id, err = parseJobID(number)
		if err != nil {
			return err
		}
		message = &header
		peek := header
		command, err = peek.nextSpaceDelimitedParameter()
		if err != nil {
			return fmt.Errorf("missing command for job %s", id)
		}
		if command == "ERROR" || command == "VERSION" || command == "EXTENSIONS" {
			return fmt.Errorf("%s must not have a job tag", command)
		}
	}
	j := jobs[id]
	if command == "VALUE" {
		if j == nil || !j.deliver(message) {
			return fmt.Errorf("unexpected VALUE for job %q", id)
		}
		return nil
	}
	// Legacy query parsers retain their diagnostics for a non-VALUE reply.
	if !s.async && j != nil && j.deliver(message) {
		return nil
	}
	if j == nil {
		j = newJob(s, id, s.async)
		jobs[id] = j
		workers.Add(1)
		go func() {
			defer workers.Done()
			j.work(handle)
		}()
	}
	j.enqueue(message)
	return nil
}
