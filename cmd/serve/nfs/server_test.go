//go:build unix

package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// blockingListFs wraps an fs.Fs and blocks List on blockDir until released.
type blockingListFs struct {
	fs.Fs
	blockDir string
	started  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (b *blockingListFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	if dir == b.blockDir {
		b.once.Do(func() { close(b.started) })
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.Fs.List(ctx, dir)
}

func sendRPCCall(t *testing.T, c net.Conn, xid, prog, vers, proc uint32, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	header := []uint32{
		xid, 0, 2, // xid, CALL, RPC version 2
		prog, vers, proc,
		0, 0, // AUTH_NONE credential
		0, 0, // AUTH_NONE verifier
	}
	for _, f := range header {
		require.NoError(t, binary.Write(&buf, binary.BigEndian, f))
	}
	buf.Write(body)
	payload := buf.Bytes()
	msg := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(msg, uint32(len(payload))|1<<31)
	copy(msg[4:], payload)
	_, err := c.Write(msg)
	require.NoError(t, err)
}

func readRPCReply(t *testing.T, c net.Conn, timeout time.Duration) (xid uint32, body []byte, ok bool) {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(timeout)))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	var mark [4]byte
	if _, err := io.ReadFull(c, mark[:]); err != nil {
		if ne, isNet := err.(net.Error); isNet && ne.Timeout() {
			return 0, nil, false
		}
		require.NoError(t, err)
	}
	rec := make([]byte, binary.BigEndian.Uint32(mark[:])&^(1<<31))
	_, err := io.ReadFull(c, rec)
	require.NoError(t, err)
	return binary.BigEndian.Uint32(rec[:4]), rec, true
}

// TestServerConcurrentHandlers verifies that a request blocked on the backend
// does not stall other requests on the same TCP connection.
func TestServerConcurrentHandlers(t *testing.T) {
	ctx := t.Context()
	base, err := fs.NewFs(ctx, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, base.Mkdir(ctx, "slow"))

	bfs := &blockingListFs{
		Fs:       base,
		blockDir: "slow",
		started:  make(chan struct{}),
		release:  make(chan struct{}),
	}

	opt := vfscommon.Opt
	opt.CacheMode = vfscommon.CacheModeOff
	v := vfs.New(ctx, bfs, &opt)
	defer v.Shutdown()

	srvOpt := Opt
	srvOpt.ListenAddr = "127.0.0.1:0"
	s, err := NewServer(ctx, v, &srvOpt)
	require.NoError(t, err)
	defer func() { _ = s.Shutdown() }()
	go func() { _ = s.Serve() }()

	conn, err := net.Dial("tcp", s.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Mount "/" via MOUNTv3 MNT (prog 100005, vers 3, proc 1) to obtain the root handle.
	var mountArgs bytes.Buffer
	require.NoError(t, xdr.Write(&mountArgs, "/"))
	sendRPCCall(t, conn, 1, 100005, 3, 1, mountArgs.Bytes())
	xid, reply, ok := readRPCReply(t, conn, 5*time.Second)
	require.True(t, ok, "mount reply timed out")
	require.Equal(t, uint32(1), xid)

	// Parse root handle from MOUNT reply (skip 24-byte RPC reply header + 4-byte mount status).
	r := bytes.NewReader(reply[24:])
	mountStatus, err := xdr.ReadUint32(r)
	require.NoError(t, err)
	require.Equal(t, uint32(0), mountStatus)
	rootFH, err := xdr.ReadOpaque(r)
	require.NoError(t, err)

	// LOOKUP "slow" (NFSv3 prog 100003, vers 3, proc 3) to get its handle.
	var lookupArgs bytes.Buffer
	require.NoError(t, xdr.Write(&lookupArgs, rootFH))
	require.NoError(t, xdr.Write(&lookupArgs, "slow"))
	sendRPCCall(t, conn, 2, 100003, 3, 3, lookupArgs.Bytes())
	xid, reply, ok = readRPCReply(t, conn, 5*time.Second)
	require.True(t, ok, "lookup reply timed out")
	require.Equal(t, uint32(2), xid)

	r = bytes.NewReader(reply[24:])
	lookupStatus, err := xdr.ReadUint32(r)
	require.NoError(t, err)
	require.Equal(t, uint32(0), lookupStatus)
	slowFH, err := xdr.ReadOpaque(r)
	require.NoError(t, err)

	// Send READDIR (proc 16) on "slow", which blocks in blockingListFs.List.
	var readdirArgs bytes.Buffer
	require.NoError(t, xdr.Write(&readdirArgs, slowFH))
	require.NoError(t, xdr.Write(&readdirArgs, uint64(0))) // cookie
	require.NoError(t, xdr.Write(&readdirArgs, uint64(0))) // cookieverf
	require.NoError(t, xdr.Write(&readdirArgs, uint32(4096)))
	sendRPCCall(t, conn, 3, 100003, 3, 16, readdirArgs.Bytes())

	select {
	case <-bfs.started:
	case <-time.After(5 * time.Second):
		t.Fatal("READDIR did not reach backend List")
	}

	// While READDIR is blocked, send NFSv3 NULL (proc 0) on the same connection.
	sendRPCCall(t, conn, 4, 100003, 3, 0, nil)

	xid, _, ok = readRPCReply(t, conn, 2*time.Second)
	if !ok || xid != 4 {
		close(bfs.release)
		t.Fatalf("fast request blocked behind slow backend call: xid=%d received=%v (want 4)", xid, ok)
	}

	close(bfs.release)
	xid, _, ok = readRPCReply(t, conn, 5*time.Second)
	require.True(t, ok, "unblocked READDIR reply timed out")
	require.Equal(t, uint32(3), xid)
}
