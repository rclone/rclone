package gitannex

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const shutdownTestTimeout = 2 * time.Second

func shutdownWait(t *testing.T, done <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(shutdownTestTimeout):
		t.Fatal(message)
	}
}

func shutdownResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(shutdownTestTimeout):
		t.Fatal("session did not return after cancellation")
		return nil
	}
}

type shutdownBlockingCloser struct {
	entered  chan struct{}
	release  chan struct{}
	returned chan struct{}
	calls    atomic.Int32
}

func (r *shutdownBlockingCloser) Read([]byte) (int, error) { return 0, io.EOF }

func (r *shutdownBlockingCloser) Close() error {
	if r.calls.Add(1) == 1 {
		close(r.entered)
		defer close(r.returned)
	}
	<-r.release
	return nil
}

func TestShutdownStopDoesNotWaitForClose(t *testing.T) {
	input := &shutdownBlockingCloser{
		entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
	}
	s := newSession(input, io.Discard)
	first := errors.New("first shutdown cause")
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(input.release)
		shutdownWait(t, firstDone, "first stop did not finish after releasing Close")
		shutdownWait(t, secondDone, "second stop did not finish after releasing Close")
		shutdownWait(t, input.returned, "Close did not return after release")
	})
	go func() {
		s.stop(first)
		close(firstDone)
	}()
	shutdownWait(t, input.entered, "stop did not attempt to close its input")
	go func() {
		s.stop(errors.New("later shutdown cause"))
		close(secondDone)
	}()
	require.ErrorIs(t, context.Cause(s.ctx), first)
	// Close remains blocked until cleanup, including on the failing implementation.
	shutdownWait(t, firstDone, "stop waited for a blocking Close")
	shutdownWait(t, secondDone, "repeated stop waited for a blocking Close")
	require.EqualValues(t, 1, input.calls.Load())
	require.ErrorIs(t, context.Cause(s.ctx), first)
}

func TestShutdownConcurrentCausesPreserveFirst(t *testing.T) {
	for _, first := range []error{errors.New("first operation failure"), io.EOF} {
		t.Run(first.Error(), func(t *testing.T) {
			input := &shutdownBlockingCloser{
				entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
			}
			s := newSession(input, io.Discard)
			var releaseOnce sync.Once
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(input.release) })
				shutdownWait(t, s.done, "session did not finish after releasing Close")
			})
			s.stop(first)
			shutdownWait(t, input.entered, "stop did not attempt Close")
			s.mu.Lock()
			deadline := s.deadline
			s.mu.Unlock()
			start := make(chan struct{})
			causes := []error{io.EOF, errors.New("received error message from git-annex: later ERROR"), context.Canceled, first}
			ready := make(chan struct{}, len(causes))
			var competitors sync.WaitGroup
			for _, cause := range causes {
				competitors.Add(1)
				go func() {
					defer competitors.Done()
					ready <- struct{}{}
					<-start
					s.stop(cause)
				}()
			}
			for range causes {
				<-ready
			}
			competitorsDone := make(chan struct{})
			go func() {
				competitors.Wait()
				close(competitorsDone)
			}()
			close(start)
			shutdownWait(t, competitorsDone, "competing stop calls did not return")
			require.Equal(t, first, context.Cause(s.ctx))
			s.mu.Lock()
			currentDeadline, state := s.deadline, s.state
			s.mu.Unlock()
			require.Equal(t, deadline, currentDeadline)
			require.Equal(t, sessionStopping, state)
			releaseOnce.Do(func() { close(input.release) })
			shutdownWait(t, s.done, "session did not finish after releasing Close")
			if first == io.EOF {
				require.NoError(t, s.wait())
			} else {
				require.ErrorIs(t, s.wait(), first)
			}
			require.EqualValues(t, 1, input.calls.Load())
		})
	}
}

func TestShutdownCleanupTimeoutPreservesAbsoluteDeadline(t *testing.T) {
	for _, first := range []error{errors.New("first operation failure"), io.EOF} {
		t.Run(first.Error(), func(t *testing.T) {
			input := &shutdownBlockingCloser{
				entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
			}
			s := newSession(input, io.Discard)
			s.shutdownGrace = 200 * time.Millisecond
			var releaseOnce sync.Once
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(input.release) })
				shutdownWait(t, input.returned, "Close did not return after release")
				shutdownWait(t, s.done, "session did not finish after releasing Close")
			})
			s.stop(first)
			shutdownWait(t, input.entered, "stop did not attempt Close")
			s.mu.Lock()
			deadline := s.deadline
			s.mu.Unlock()
			waited := make(chan error, 1)
			go func() { waited <- s.wait() }()
			err := shutdownResult(t, waited)
			require.ErrorIs(t, err, errCleanupTimeout)
			require.ErrorIs(t, err, first)
			require.False(t, time.Now().Before(deadline), "cleanup timed out before its deadline")
			select {
			case <-s.done:
				t.Fatal("session reported complete while Close was blocked")
			default:
			}
			s.stop(errors.New("later failure after cleanup timeout"))
			s.mu.Lock()
			currentDeadline, state := s.deadline, s.state
			s.mu.Unlock()
			require.Equal(t, deadline, currentDeadline)
			require.Equal(t, sessionStopping, state)
			require.Equal(t, first, context.Cause(s.ctx))
			go func() { waited <- s.wait() }()
			select {
			case err = <-waited:
				require.ErrorIs(t, err, errCleanupTimeout)
				require.ErrorIs(t, err, first)
			case <-time.After(s.shutdownGrace / 2):
				t.Fatal("a repeated wait granted a fresh shutdown grace period")
			}
			releaseOnce.Do(func() { close(input.release) })
			shutdownWait(t, input.returned, "Close did not return after release")
			shutdownWait(t, s.done, "session did not finish after releasing Close")
			s.mu.Lock()
			state = s.state
			s.mu.Unlock()
			require.Equal(t, sessionEnded, state)
			require.EqualValues(t, 1, input.calls.Load())
			err = s.wait()
			require.ErrorIs(t, err, errCleanupTimeout)
			require.ErrorIs(t, err, first)
		})
	}
}

func TestShutdownLateFirstWaitRetainsTimeout(t *testing.T) {
	input := &shutdownBlockingCloser{
		entered: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
	}
	s := newSession(input, io.Discard)
	s.shutdownGrace = 100 * time.Millisecond
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(input.release) })
		shutdownWait(t, s.done, "session did not finish after releasing Close")
	})
	s.stop(io.EOF)
	shutdownWait(t, input.entered, "stop did not attempt Close")
	s.mu.Lock()
	deadline := s.deadline
	s.mu.Unlock()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	<-timer.C
	releaseOnce.Do(func() { close(input.release) })
	shutdownWait(t, s.done, "session did not finish after releasing Close")
	err := s.wait()
	require.ErrorIs(t, err, errCleanupTimeout)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, io.EOF, context.Cause(s.ctx))
}

type shutdownSharedStream struct {
	readEntered  chan struct{}
	readReturned chan struct{}
	writeEntered chan struct{}
	closed       chan struct{}
	closeOnce    sync.Once
	writeOnce    sync.Once
	closeCount   atomic.Int32
}

func (s *shutdownSharedStream) Read([]byte) (int, error) {
	close(s.readEntered)
	defer close(s.readReturned)
	<-s.closed
	return 0, io.EOF
}

func (s *shutdownSharedStream) Write(data []byte) (int, error) {
	s.writeOnce.Do(func() { close(s.writeEntered) })
	return len(data), nil
}

func (s *shutdownSharedStream) Close() error {
	s.closeCount.Add(1)
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func TestShutdownClosesSharedStreamOnce(t *testing.T) {
	stream := &shutdownSharedStream{
		readEntered: make(chan struct{}), readReturned: make(chan struct{}),
		writeEntered: make(chan struct{}), closed: make(chan struct{}),
	}
	s := newSession(stream, stream)
	done := make(chan error, 1)
	go func() {
		done <- s.run(func(*job, *messageParser) error {
			return errors.New("unexpected shared-stream request")
		}, func(*messageParser) bool { return false })
	}()
	t.Cleanup(func() {
		s.stop(context.Canceled)
		shutdownWait(t, s.done, "shared stream session did not finish")
	})
	shutdownWait(t, stream.readEntered, "shared stream reader did not begin")
	shutdownWait(t, stream.writeEntered, "shared stream writer did not begin")
	failure := errors.New("stop shared stream")
	s.stop(failure)
	require.ErrorIs(t, shutdownResult(t, done), failure)
	shutdownWait(t, s.done, "shared stream session did not finish")
	shutdownWait(t, stream.readReturned, "shared stream reader did not exit")
	shutdownWait(t, s.writerDone, "shared stream writer did not exit")
	require.EqualValues(t, 1, stream.closeCount.Load())
}

type shutdownFailingCloser struct {
	err   error
	calls atomic.Int32
}

func (r *shutdownFailingCloser) Read([]byte) (int, error) { return 0, io.EOF }

func (r *shutdownFailingCloser) Close() error {
	r.calls.Add(1)
	return r.err
}

func TestShutdownCloseFailureAfterEOF(t *testing.T) {
	failure := errors.New("input Close failed")
	input := &shutdownFailingCloser{err: failure}
	s := newSession(input, io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- s.run(func(*job, *messageParser) error {
			return errors.New("unexpected request after EOF")
		}, func(*messageParser) bool { return false })
	}()
	err := shutdownResult(t, done)
	shutdownWait(t, s.done, "session owners did not finish after Close returned")
	require.Equal(t, io.EOF, context.Cause(s.ctx))
	require.EqualValues(t, 1, input.calls.Load())
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, s.wait(), failure)
}

type shutdownPipe struct {
	file          *os.File
	readEntered   chan struct{}
	readReturned  chan struct{}
	writeEntered  chan struct{}
	writeReturned chan struct{}
	closed        chan struct{}
	readOnce      sync.Once
	readDoneOnce  sync.Once
	writeOnce     sync.Once
	writeDoneOnce sync.Once
	closeOnce     sync.Once
	closeCount    atomic.Int32
	reads         atomic.Int32
	readExits     atomic.Int32
	writes        atomic.Int32
	writeExits    atomic.Int32
}

func newShutdownPipe(file *os.File) *shutdownPipe {
	return &shutdownPipe{
		file: file, readEntered: make(chan struct{}), readReturned: make(chan struct{}),
		writeEntered: make(chan struct{}), writeReturned: make(chan struct{}), closed: make(chan struct{}),
	}
}

func (p *shutdownPipe) Read(data []byte) (int, error) {
	p.reads.Add(1)
	p.readOnce.Do(func() { close(p.readEntered) })
	n, err := p.file.Read(data)
	p.readExits.Add(1)
	p.readDoneOnce.Do(func() { close(p.readReturned) })
	return n, err
}

func (p *shutdownPipe) Write(data []byte) (int, error) {
	p.writes.Add(1)
	p.writeOnce.Do(func() { close(p.writeEntered) })
	n, err := p.file.Write(data)
	p.writeExits.Add(1)
	p.writeDoneOnce.Do(func() { close(p.writeReturned) })
	return n, err
}

func (p *shutdownPipe) Close() error {
	p.closeCount.Add(1)
	err := p.file.Close()
	p.closeOnce.Do(func() { close(p.closed) })
	return err
}

func shutdownOSPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return r, w
}

// shutdownRead leaves the pipe open after a successful read.
func shutdownRead(t *testing.T, file *os.File, read func() error) {
	t.Helper()
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = read()
	}()
	defer func() {
		select {
		case <-done:
			return
		default:
		}
		// Pipes may not support deadlines, so a timed-out read needs Close.
		_ = file.Close()
		shutdownWait(t, done, "pipe reader did not exit after cleanup")
	}()
	shutdownWait(t, done, "pipe read did not complete")
	require.NoError(t, err)
}

func TestShutdownInterruptsOwnedPipeReader(t *testing.T) {
	reader, _ := shutdownOSPipe(t)
	input := newShutdownPipe(reader)
	s := newSession(input, io.Discard)
	failure := errors.New("cancel blocked pipe reader")
	done := make(chan error, 1)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		done <- s.run(func(*job, *messageParser) error {
			return errors.New("unexpected request")
		}, func(*messageParser) bool { return false })
	}()
	t.Cleanup(func() {
		s.stop(context.Canceled)
		shutdownWait(t, runDone, "reader session did not return after cleanup")
	})
	shutdownWait(t, input.readEntered, "reader did not enter the OS pipe Read")
	s.stop(failure)
	require.ErrorIs(t, shutdownResult(t, done), failure)
	shutdownWait(t, input.readReturned, "owned OS pipe Read did not return")
	shutdownWait(t, input.closed, "owned OS pipe input was not closed")
	require.EqualValues(t, 1, input.closeCount.Load())
	require.Equal(t, input.reads.Load(), input.readExits.Load())
}

func TestShutdownInterruptsOwnedPipeWriterAndSenders(t *testing.T) {
	reader, writer := shutdownOSPipe(t)
	output := newShutdownPipe(writer)
	s := newSession(strings.NewReader(""), output)
	failure := errors.New("cancel blocked pipe writer")
	const senders = 4
	var workers sync.WaitGroup
	allDone := make(chan struct{})
	waitForSenders := sync.OnceFunc(func() {
		go func() {
			workers.Wait()
			close(allDone)
		}()
	})
	t.Cleanup(func() {
		// The peer is kept open until all cancellation assertions have run.
		s.stop(context.Canceled)
		_ = reader.Close()
		_ = writer.Close()
		waitForSenders()
		shutdownWait(t, allDone, "senders remained blocked after pipe cleanup")
		shutdownWait(t, s.done, "writer session did not finish after cleanup")
	})
	workers.Add(1)
	go func() {
		defer workers.Done()
		s.sendMsg("DEBUG " + strings.Repeat("x", 8<<20))
	}()
	shutdownWait(t, output.writeEntered, "writer did not enter the OS pipe Write")
	var firstByte [1]byte
	shutdownRead(t, reader, func() error {
		_, err := io.ReadFull(reader, firstByte[:])
		return err
	})
	select {
	case <-output.writeReturned:
		t.Fatal("large OS pipe Write returned before cancellation")
	default:
	}
	started := make(chan struct{}, senders-1)
	for range senders - 1 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			started <- struct{}{}
			s.sendMsg("DEBUG waiting for output")
		}()
	}
	// Wait starts only after the final Add, or during failure cleanup.
	waitForSenders()
	for range senders - 1 {
		<-started
	}
	s.stop(failure)
	shutdownWait(t, allDone, "output senders did not return after cancellation")
	shutdownWait(t, output.writeReturned, "owned OS pipe Write did not return")
	shutdownWait(t, output.closed, "owned OS pipe output was not closed")
	require.EqualValues(t, 1, output.closeCount.Load())
	require.EqualValues(t, 1, output.writes.Load())
	require.Equal(t, output.writes.Load(), output.writeExits.Load())
	require.ErrorIs(t, context.Cause(s.ctx), failure)
}

func TestShutdownRejectsOrdinaryErrorOutput(t *testing.T) {
	var output bytes.Buffer
	s := newSession(strings.NewReader(""), &output)
	s.stop(errors.New("session stopped"))
	s.sendMsg("ERROR forged final diagnostic")
	newJob(s, "", false).sendMsg("ERROR forged job diagnostic")
	require.Empty(t, output.String())
}

func TestShutdownCancelWithValue(t *testing.T) {
	for _, name := range []string{"ValueBeforeCancel", "CancelBeforeValue", "Concurrent"} {
		t.Run(name, func(t *testing.T) {
			entered, release, writeDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			s := newSession(strings.NewReader(""), queryPeer(func(data []byte) (int, error) {
				close(entered)
				<-release
				close(writeDone)
				return len(data), nil
			}))
			j := newJob(s, "1", true)
			failure := errors.New("query canceled with VALUE ready")
			done := make(chan error, 1)
			var releaseOnce sync.Once
			t.Cleanup(func() {
				s.stop(context.Canceled)
				releaseOnce.Do(func() { close(release) })
				shutdownWait(t, writeDone, "controlled query writer did not return")
				shutdownWait(t, s.done, "controlled query session did not finish")
			})
			go func() {
				message, err := j.query("GETCONFIG name")
				if message != nil {
					done <- errors.New("query accepted VALUE after cancellation")
					return
				}
				done <- err
			}()
			shutdownWait(t, entered, "query did not register its waiter and enter Write")
			switch name {
			case "ValueBeforeCancel":
				require.True(t, j.deliver(&messageParser{line: "VALUE value"}))
				s.stop(failure)
			case "CancelBeforeValue":
				s.stop(failure)
				j.deliver(&messageParser{line: "VALUE value"})
			case "Concurrent":
				start, actionsDone := make(chan struct{}), make(chan struct{})
				ready := make(chan struct{}, 2)
				var actions sync.WaitGroup
				for _, action := range []func(){
					func() { s.stop(failure) },
					func() { j.deliver(&messageParser{line: "VALUE value"}) },
				} {
					actions.Add(1)
					go func() {
						defer actions.Done()
						ready <- struct{}{}
						<-start
						action()
					}()
				}
				<-ready
				<-ready
				go func() {
					actions.Wait()
					close(actionsDone)
				}()
				close(start)
				shutdownWait(t, actionsDone, "concurrent VALUE and cancellation did not finish")
			}
			releaseOnce.Do(func() { close(release) })
			require.ErrorIs(t, shutdownResult(t, done), failure)
			j.mu.Lock()
			pending := j.pending
			j.mu.Unlock()
			require.Nil(t, pending)
		})
	}
}

func TestShutdownDiscardsQueuedRequests(t *testing.T) {
	s := newSession(strings.NewReader(""), io.Discard)
	j := newJob(s, "1", true)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var releaseOnce sync.Once
	t.Cleanup(func() {
		s.stop(context.Canceled)
		releaseOnce.Do(func() { close(release) })
		shutdownWait(t, done, "worker did not return after cleanup")
	})
	j.enqueue(&messageParser{line: "FIRST"})
	go func() {
		defer close(done)
		j.work(func(*job, *messageParser) error {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return nil
		})
	}()
	shutdownWait(t, entered, "worker did not start its first request")
	j.enqueue(&messageParser{line: "QUEUED one"})
	j.enqueue(&messageParser{line: "QUEUED two"})
	s.stop(errors.New("cancel queued operations"))
	j.enqueue(&messageParser{line: "QUEUED after cancellation"})
	releaseOnce.Do(func() { close(release) })
	shutdownWait(t, done, "worker did not return after cancellation")
	require.EqualValues(t, 1, calls.Load())
	j.mu.Lock()
	queued, pending := len(j.queue), j.pending
	j.mu.Unlock()
	require.Zero(t, queued, "stopped job retained queued request references")
	require.Nil(t, pending)
}

func shutdownReadLine(t *testing.T, reader *bufio.Reader, file *os.File) string {
	t.Helper()
	var line string
	shutdownRead(t, file, func() error {
		var err error
		line, err = reader.ReadString('\n')
		return err
	})
	return strings.TrimSuffix(line, "\n")
}

func TestShutdownRepeatedSessionsReclaimOwnedResources(t *testing.T) {
	for iteration := range 20 {
		t.Run(string(rune('A'+iteration)), func(t *testing.T) {
			inputReader, inputPeer := shutdownOSPipe(t)
			outputPeer, outputWriter := shutdownOSPipe(t)
			input, output := newShutdownPipe(inputReader), newShutdownPipe(outputWriter)
			s := newSession(input, output)
			workerDone := make(chan struct{})
			done := make(chan error, 1)
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				done <- s.run(func(j *job, _ *messageParser) error {
					defer close(workerDone)
					_, err := j.query("GETCONFIG name")
					return err
				}, func(*messageParser) bool { return false })
			}()
			t.Cleanup(func() {
				s.stop(context.Canceled)
				shutdownWait(t, runDone, "repeated session did not return after cleanup")
			})
			peerReader := bufio.NewReader(outputPeer)
			require.Equal(t, "VERSION 1", shutdownReadLine(t, peerReader, outputPeer))
			_, err := io.WriteString(inputPeer, "PREPARE\n")
			require.NoError(t, err)
			require.Equal(t, "GETCONFIG name", shutdownReadLine(t, peerReader, outputPeer))
			failure := errors.New("cancel repeated session")
			s.stop(failure)
			require.ErrorIs(t, shutdownResult(t, done), failure)
			shutdownWait(t, s.done, "session owners did not finish")
			shutdownWait(t, s.writerDone, "output owner did not exit")
			shutdownWait(t, workerDone, "query worker did not exit")
			shutdownWait(t, input.closed, "session input was not closed")
			shutdownWait(t, output.closed, "session output was not closed")
			require.EqualValues(t, 1, input.closeCount.Load())
			require.EqualValues(t, 1, output.closeCount.Load())
			require.Equal(t, input.reads.Load(), input.readExits.Load())
			require.Equal(t, output.writes.Load(), output.writeExits.Load())
			tasksDone := make(chan struct{})
			go func() {
				s.tasks.Wait()
				close(tasksDone)
			}()
			shutdownWait(t, tasksDone, "reader, writer, or worker remained active")
			s.mu.Lock()
			state := s.state
			s.mu.Unlock()
			require.Equal(t, sessionEnded, state)
			require.ErrorIs(t, inputReader.Close(), os.ErrClosed)
			require.ErrorIs(t, outputWriter.Close(), os.ErrClosed)
		})
	}
}

func TestShutdownRejectsAsyncDuringLegacyOperation(t *testing.T) {
	for _, query := range []bool{true, false} {
		name := "Operation"
		if query {
			name = "PendingValue"
		}
		t.Run(name, func(t *testing.T) {
			inputReader, inputPeer := shutdownOSPipe(t)
			outputPeer, outputWriter := shutdownOSPipe(t)
			s := newSession(inputReader, outputWriter)
			entered := make(chan struct{})
			done := make(chan error, 1)
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				done <- s.run(func(j *job, _ *messageParser) error {
					close(entered)
					if query {
						_, err := j.query("GETCONFIG name")
						return err
					}
					<-j.ctx.Done()
					return context.Cause(j.ctx)
				}, func(message *messageParser) bool {
					return strings.Contains(message.finalParameter(), "ASYNC")
				})
			}()
			t.Cleanup(func() {
				s.stop(context.Canceled)
				shutdownWait(t, runDone, "legacy session did not return after cleanup")
			})
			peerReader := bufio.NewReader(outputPeer)
			require.Equal(t, "VERSION 1", shutdownReadLine(t, peerReader, outputPeer))
			_, err := io.WriteString(inputPeer, "PREPARE\n")
			require.NoError(t, err)
			shutdownWait(t, entered, "legacy operation did not begin")
			if query {
				require.Equal(t, "GETCONFIG name", shutdownReadLine(t, peerReader, outputPeer))
			}
			_, err = io.WriteString(inputPeer, "EXTENSIONS ASYNC\n")
			require.NoError(t, err)
			require.ErrorContains(t, shutdownResult(t, done), "ASYNC")
			var remaining []byte
			shutdownRead(t, outputPeer, func() error {
				var err error
				remaining, err = io.ReadAll(peerReader)
				return err
			})
			require.NotContains(t, string(remaining), "EXTENSIONS ASYNC")
		})
	}
}
