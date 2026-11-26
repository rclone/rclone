package gitannex

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestShutdownOutputFinalErrorIsLastCompleteLine(t *testing.T) {
	peer, writer := shutdownOSPipe(t)
	output := newShutdownPipe(writer)
	s := newSession(strings.NewReader(""), output)
	s.reportErrors = true
	var captured []byte
	var readErr error
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		captured, readErr = io.ReadAll(peer)
	}()
	t.Cleanup(func() {
		s.stop(context.Canceled)
		_ = writer.Close()
		shutdownWait(t, s.done, "output session did not finish")
		shutdownWait(t, peerDone, "output peer did not finish reading")
	})
	s.sendMsg("VERSION 1")
	s.sendMsg("DEBUG before shutdown")
	failure := errors.New("operation failed")
	s.stop(failure)
	s.sendMsg("DEBUG after cancellation")
	s.sendMsg("ERROR forged diagnostic")
	s.stop(errors.New("later failure"))
	require.ErrorIs(t, s.wait(), failure)
	shutdownWait(t, s.done, "output session did not finish")
	shutdownWait(t, s.writerDone, "output owner did not exit")
	s.sendMsg("DEBUG after cleanup")
	newJob(s, "1", true).sendMsg("ERROR forged job diagnostic")
	shutdownWait(t, peerDone, "output peer did not finish reading")
	require.NoError(t, readErr)
	require.Equal(t, "VERSION 1\nDEBUG before shutdown\nERROR operation failed\n", string(captured))
	require.EqualValues(t, 3, output.writes.Load())
	require.Equal(t, output.writes.Load(), output.writeExits.Load())
	require.EqualValues(t, 1, output.closeCount.Load())
}

func TestShutdownOutputDoesNotRetryDamagedWriter(t *testing.T) {
	failure := errors.New("output failed")
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"WriteFailure", failure, failure},
		{"WriteEOF", io.EOF, io.EOF},
		{"ShortWrite", nil, io.ErrShortWrite},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts []string
			s := newSession(strings.NewReader(""), queryPeer(func(data []byte) (int, error) {
				attempts = append(attempts, string(data))
				return 0, test.err
			}))
			s.reportErrors = true
			s.sendMsg("VERSION 1")
			err := s.wait()
			require.ErrorIs(t, err, test.want)
			require.ErrorContains(t, err, "error sending message")
			shutdownWait(t, s.done, "damaged output session did not finish")
			shutdownWait(t, s.writerDone, "damaged output owner did not exit")
			s.sendMsg("ERROR retry after failure")
			require.Equal(t, []string{"VERSION 1\n"}, attempts)
		})
	}
}

func TestShutdownOutputAbandonsInFlightLine(t *testing.T) {
	entered, release, senderDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var attempts []string
	var enteredOnce sync.Once
	s := newSession(strings.NewReader(""), queryPeer(func(data []byte) (int, error) {
		attempts = append(attempts, string(data))
		enteredOnce.Do(func() { close(entered) })
		<-release
		return 4, io.ErrClosedPipe
	}))
	s.reportErrors = true
	var releaseOnce sync.Once
	t.Cleanup(func() {
		s.stop(context.Canceled)
		releaseOnce.Do(func() { close(release) })
		shutdownWait(t, senderDone, "sender did not finish after cleanup")
		shutdownWait(t, s.done, "in-flight output session did not finish")
	})
	go func() {
		defer close(senderDone)
		s.sendMsg("VERSION 1")
	}()
	shutdownWait(t, entered, "ordinary output did not enter Write")
	failure := errors.New("cancel partial output")
	s.stop(failure)
	shutdownWait(t, senderDone, "sender did not observe cancellation while Write remained blocked")
	releaseOnce.Do(func() { close(release) })
	require.ErrorIs(t, s.wait(), failure)
	shutdownWait(t, s.done, "in-flight output session did not finish")
	shutdownWait(t, s.writerDone, "in-flight output owner did not exit")
	require.Equal(t, []string{"VERSION 1\n"}, attempts)
	require.Equal(t, failure, context.Cause(s.ctx))
}

func TestShutdownOutputReclaimsBlockedFinalErrorPipe(t *testing.T) {
	peer, writer := shutdownOSPipe(t)
	output := newShutdownPipe(writer)
	s := newSession(strings.NewReader(""), output)
	s.reportErrors = true
	s.shutdownGrace = time.Second
	t.Cleanup(func() {
		s.stop(context.Canceled)
		_ = writer.Close()
		_ = peer.Close()
		shutdownWait(t, s.done, "final diagnostic session did not finish after cleanup")
	})
	require.True(t, s.startWriter())
	failure := errors.New(strings.Repeat("long diagnostic ", 1<<19))
	s.stop(failure)
	shutdownWait(t, output.writeEntered, "final diagnostic did not enter Write")
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(shutdownTestTimeout)))
	var firstByte [1]byte
	_, err := io.ReadFull(peer, firstByte[:])
	require.NoError(t, err)
	require.Equal(t, byte('E'), firstByte[0])
	// Leave the peer open and unread while the diagnostic window expires.
	waited := make(chan error, 1)
	go func() { waited <- s.wait() }()
	err = shutdownResult(t, waited)
	require.False(t, errors.Is(err, errCleanupTimeout), "final diagnostic exhausted the shutdown grace period")
	require.True(t, errors.Is(err, failure), "shutdown did not preserve the first cause")
	shutdownWait(t, s.done, "final diagnostic owners did not finish")
	shutdownWait(t, s.writerDone, "final diagnostic output owner did not exit")
	shutdownWait(t, output.writeReturned, "final diagnostic Write did not return")
	shutdownWait(t, output.closed, "final diagnostic output was not closed")
	require.EqualValues(t, 1, output.writes.Load())
	require.EqualValues(t, 1, output.writeExits.Load())
	require.EqualValues(t, 1, output.closeCount.Load())
	_, err = peer.Stat()
	require.NoError(t, err, "the peer must remain open until after the cleanup assertions")
}

func TestShutdownOutputReclaimsBlockedVerbosePipe(t *testing.T) {
	peer, writer := shutdownOSPipe(t)
	debug := newShutdownPipe(writer)
	s := newSession(strings.NewReader(""), io.Discard)
	s.debugWriter = debug
	s.verbose = true
	s.shutdownGrace = time.Second
	t.Cleanup(func() {
		s.stop(context.Canceled)
		_ = writer.Close()
		_ = peer.Close()
		shutdownWait(t, s.done, "verbose session did not finish after cleanup")
	})
	s.debugMsg("%s", strings.Repeat("verbose diagnostic ", 1<<19))
	shutdownWait(t, debug.writeEntered, "verbose diagnostic did not enter Write")
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(shutdownTestTimeout)))
	var firstByte [1]byte
	_, err := io.ReadFull(peer, firstByte[:])
	require.NoError(t, err)
	require.Equal(t, byte('v'), firstByte[0])
	select {
	case <-debug.writeReturned:
		t.Fatal("verbose Write returned before cancellation")
	default:
	}
	failure := errors.New("cancel blocked verbose output")
	s.stop(failure)
	waited := make(chan error, 1)
	go func() { waited <- s.wait() }()
	err = shutdownResult(t, waited)
	require.NotErrorIs(t, err, errCleanupTimeout)
	require.ErrorIs(t, err, failure)
	shutdownWait(t, s.done, "verbose owners did not finish")
	shutdownWait(t, debug.writeReturned, "verbose Write did not return")
	shutdownWait(t, debug.closed, "verbose output was not closed")
	require.EqualValues(t, 1, debug.writes.Load())
	require.EqualValues(t, 1, debug.writeExits.Load())
	require.EqualValues(t, 1, debug.closeCount.Load())
	tasksDone := make(chan struct{})
	go func() {
		s.tasks.Wait()
		close(tasksDone)
	}()
	shutdownWait(t, tasksDone, "verbose owner remained active")
	_, err = peer.Stat()
	require.NoError(t, err, "the peer must remain open until after the cleanup assertions")
}
