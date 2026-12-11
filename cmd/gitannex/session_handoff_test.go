package gitannex

import (
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestLegacyReplyRemainsBusyUntilWriterAccepts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		globalEntered, globalRelease := make(chan struct{}), make(chan struct{})
		replyEntered, replyRelease := make(chan struct{}), make(chan struct{})
		var globalOnce, replyOnce sync.Once
		releaseGlobal := func() { globalOnce.Do(func() { close(globalRelease) }) }
		releaseReply := func() { replyOnce.Do(func() { close(replyRelease) }) }
		s := newSession(strings.NewReader(""), queryPeer(func(data []byte) (int, error) {
			switch string(data) {
			case "EXTENSIONS\n":
				close(globalEntered)
				<-globalRelease
			case "COST 200\n":
				close(replyEntered)
				<-replyRelease
			}
			return len(data), nil
		}))
		globalDone := make(chan struct{})
		defer func() {
			releaseGlobal()
			releaseReply()
			s.stop(io.EOF)
			require.NoError(t, s.wait())
			<-globalDone
		}()
		go func() {
			s.sendMsg("EXTENSIONS")
			close(globalDone)
		}()
		<-globalEntered
		require.NoError(t, s.dispatch(&messageParser{line: "GETCOST"}, func(j *job, _ *messageParser) error {
			j.reply("COST 200")
			return nil
		}, nil))
		s.mu.Lock()
		legacy := s.jobs[""]
		s.mu.Unlock()
		// The terminal reply is queued behind the blocked global write.
		synctest.Wait()
		require.True(t, legacy.busy(), "a terminal reply waiting for the writer must keep the serial job busy")
		releaseGlobal()
		<-replyEntered
		require.False(t, legacy.busy(), "the terminal reply permits negotiation once its write begins")
		releaseReply()
	})
}

func TestAsyncNegotiationAfterLegacyReply(t *testing.T) {
	h := makeTestState(t)
	h.readLineTimeout = shutdownTestTimeout
	replied, checked, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseReply := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseReply)
	h.server.session.writer = queryPeer(func(data []byte) (int, error) {
		n, err := h.mockStdoutW.Write(data)
		if err == nil && string(data) == "COST 200\n" {
			// The peer can react to the complete reply before Write returns.
			close(replied)
			<-release
		}
		return n, err
	})
	var serialBusy bool
	h.serverDone = make(chan struct{})
	go func() {
		defer close(h.serverDone)
		defer func() { _ = h.mockStdoutW.Close() }()
		h.serverErr = h.server.session.run(h.server.handleRequest, func(message *messageParser) bool {
			h.server.session.mu.Lock()
			legacy := h.server.session.jobs[""]
			h.server.session.mu.Unlock()
			serialBusy = legacy.busy()
			close(checked)
			<-release
			return h.server.handleExtensions(message)
		})
	}()
	h.requireReadLineExact("VERSION 1")
	h.requireWriteLine("GETCOST")
	h.requireReadLineExact("COST 200")
	shutdownWait(t, replied, "legacy reply did not reach the peer")
	h.requireWriteLine("EXTENSIONS ASYNC")
	shutdownWait(t, checked, "negotiation did not inspect the serial request")
	require.False(t, serialBusy, "a completed terminal reply must permit negotiation while Write is returning")
	releaseReply()
	h.requireReadLineExact("EXTENSIONS ASYNC")
	h.requireWriteLine("J 1 GETAVAILABILITY")
	h.requireReadLineExact("J 1 AVAILABILITY GLOBAL")
	require.NoError(t, h.mockStdinW.Close())
	require.NoError(t, h.waitServer())
}
