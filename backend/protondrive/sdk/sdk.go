//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

// Package sdk runs the official Proton Drive JavaScript SDK.
//
// The SDK is bundled with the code in js and runs in an embedded JavaScript
// engine. It decides which requests to make and what to encrypt and sign.
// Go does the HTTP requests, the cryptography and the login for it.
package sdk

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
)

// Version is the version of the bundled SDK.
const Version = "0.25.0"

// Values of Node.Type
const (
	TypeFile   = "file"
	TypeFolder = "folder"
)

// Errors of the API
const (
	codeAlreadyExists = 2500
	codeNotFound      = 2501
)

// Options configure a Client.
type Options struct {
	Username        string
	Password        string
	MailboxPassword string
	TwoFactorCode   func() (string, error) // returns "" if there is none
	AppVersion      string
	Transport       http.RoundTripper
	NoCache         bool          // get the metadata of nodes from the server every time
	MaxTimer        time.Duration // limits the delays of the SDK if set, for tests

	// LoadCredentials returns the saved credentials. It is called again
	// when they expire, in case another process renewed them.
	LoadCredentials func() Credentials
	// SaveCredentials is called when the credentials change. They are
	// empty after logging out.
	SaveCredentials func(Credentials)
}

// Node is a file or a folder.
type Node struct {
	UID         string    `json:"uid"`
	ParentUID   string    `json:"parentUid"`
	Name        string    `json:"name"`
	Error       string    `json:"error"` // why Name can't be decrypted
	Type        string    `json:"type"`
	MediaType   string    `json:"mediaType"`
	Created     time.Time `json:"created"`
	Modified    time.Time `json:"modified"`
	Size        *int64    `json:"size"` // nil if unknown
	StorageSize int64     `json:"storageSize"`
	SHA1        string    `json:"sha1"` // empty if unknown
}

// Error is an error returned by the SDK.
type Error struct {
	Name       string `json:"name"`
	Message    string `json:"message"`
	Stack      string `json:"stack"`
	Code       int    `json:"code"`       // from the API if not 0
	StatusCode int    `json:"statusCode"` // from HTTP if not 0
	// ExistingUID is the node which has the name that was asked for
	ExistingUID string `json:"existingUid"`
	// IsDraft is set if ExistingUID is an unfinished upload
	IsDraft bool `json:"isDraft"`
}

func newError(encoded string) error {
	e := new(Error)
	if err := json.Unmarshal([]byte(encoded), e); err != nil {
		return fmt.Errorf("failed to decode error %q: %w", encoded, err)
	}
	return e
}

// Error satisfies the error interface
func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s (Code=%d)", e.Message, e.Code)
	}
	return e.Message
}

// Retry returns whether trying again later may help. The SDK has retried the
// individual requests already.
func (e *Error) Retry() bool {
	switch e.Name {
	case "ServerError", "RateLimitedError", "ConnectionError", "NetworkError", "TimeoutError", "IntegrityError":
		return true
	case "APIHTTPError":
		return e.StatusCode >= 500 || e.StatusCode == http.StatusRequestTimeout || e.StatusCode == http.StatusTooManyRequests
	}
	return false
}

// IsNotFound returns whether err is because a node doesn't exist or is in the
// trash.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == codeNotFound
}

// IsAlreadyExists returns whether err is because the name is in use.
func IsAlreadyExists(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == codeAlreadyExists
}

// Client is a connection to the drive of a user.
type Client struct {
	engine  *engine
	session *session
	streams registry[*stream]
	root    *Node
}

// New logs in, unless there are valid credentials, and starts the SDK.
func New(ctx context.Context, opt Options) (*Client, error) {
	pgp := newOpenPGP()
	c := &Client{session: newSession(ctx, &opt)}
	c.session.onServerTime = pgp.setServerTime
	account := newAccount(c.session, pgp)
	if err := c.connect(ctx, account); err != nil {
		return nil, err
	}

	e := newEngine(ctx)
	c.engine = e
	e.freeKey = pgp.keys.remove
	e.maxTimer = opt.MaxTimer
	for _, ops := range []map[string]asyncOp{pgp.ops(), account.ops(), {
		"fetch": c.session.fetchOp,
		"read":  c.readOp,
		"write": c.writeOp,
	}} {
		for name, op := range ops {
			e.ops[name] = op
		}
	}
	if err := e.start(); err != nil {
		return nil, fmt.Errorf("failed to start the Proton Drive SDK: %w", err)
	}
	if err := c.init(ctx); err != nil {
		e.close()
		return nil, err
	}
	return c, nil
}

// connect makes sure there is a session which can unlock the keys
func (c *Client) connect(ctx context.Context, account *account) error {
	if c.session.credentials().complete() {
		err := account.unlock(ctx)
		if err == nil || ctx.Err() != nil {
			return err
		}
		fs.Debugf(nil, "Can't use the saved Proton session, logging in again: %v", err)
	}
	if err := c.session.login(ctx); err != nil {
		return fmt.Errorf("failed to log in to Proton: %w", err)
	}
	return account.unlock(ctx)
}

func (c *Client) init(ctx context.Context) error {
	err := c.engine.call(ctx, "init", map[string]any{
		// Lets the SDK replace the drafts left by interrupted uploads of
		// this session.
		"clientUid":  "rclone-" + c.session.credentials().UID,
		"cacheNodes": !c.session.opt.NoCache,
		"debug":      fs.GetConfig(ctx).LogLevel >= fs.LogLevelDebug,
	}, nil)
	if err != nil {
		return err
	}
	if err := c.engine.call(ctx, "root", nil, &c.root); err != nil {
		return fmt.Errorf("failed to find the root folder: %w", err)
	}
	if !c.session.opt.NoCache {
		if err := c.engine.call(ctx, "subscribe", uidArgs{UID: c.root.UID}, nil); err != nil {
			return fmt.Errorf("failed to subscribe to events: %w", err)
		}
	}
	return nil
}

// Close stops the client. The session stays valid.
func (c *Client) Close() {
	c.engine.close()
}

// Logout ends the session on the server.
func (c *Client) Logout(ctx context.Context) error {
	return c.session.logout(ctx)
}

// Root returns the folder that contains everything else.
func (c *Client) Root() *Node {
	return c.root
}

// Usage returns the size of the storage in bytes and how much is in use.
func (c *Client) Usage(ctx context.Context) (total, used int64, err error) {
	user, err := c.session.user(ctx, c.session.do)
	if err != nil {
		return 0, 0, err
	}
	return user.MaxSpace, user.UsedSpace, nil
}

type uidArgs struct {
	UID       string `json:"uid"`
	ParentUID string `json:"parentUid,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Get returns the node uid as it is on the server now.
func (c *Client) Get(ctx context.Context, uid string) (node *Node, err error) {
	err = c.engine.call(ctx, "get", uidArgs{UID: uid}, &node)
	return node, err
}

// List returns the nodes in the folder uid.
func (c *Client) List(ctx context.Context, uid string) (nodes []*Node, err error) {
	err = c.engine.call(ctx, "list", uidArgs{UID: uid}, &nodes)
	return nodes, err
}

// IsEmpty returns whether there is nothing in the folder uid.
func (c *Client) IsEmpty(ctx context.Context, uid string) (empty bool, err error) {
	err = c.engine.call(ctx, "isEmpty", uidArgs{UID: uid}, &empty)
	return empty, err
}

// IsNameAvailable returns whether nothing in the folder parentUID is called
// name.
func (c *Client) IsNameAvailable(ctx context.Context, parentUID, name string) (available bool, err error) {
	err = c.engine.call(ctx, "isNameAvailable", uidArgs{ParentUID: parentUID, Name: name}, &available)
	return available, err
}

// CreateFolder makes a folder in parentUID.
func (c *Client) CreateFolder(ctx context.Context, parentUID, name string) (node *Node, err error) {
	err = c.engine.call(ctx, "createFolder", uidArgs{ParentUID: parentUID, Name: name}, &node)
	return node, err
}

// Rename changes the name of a node.
func (c *Client) Rename(ctx context.Context, uid, name string) error {
	return c.engine.call(ctx, "rename", uidArgs{UID: uid, Name: name}, nil)
}

// Move moves a node to the folder parentUID.
func (c *Client) Move(ctx context.Context, uid, parentUID string) error {
	return c.engine.call(ctx, "move", uidArgs{UID: uid, ParentUID: parentUID}, nil)
}

// Copy copies a node to name in the folder parentUID and returns the UID of
// the copy.
func (c *Client) Copy(ctx context.Context, uid, parentUID, name string) (newUID string, err error) {
	err = c.engine.call(ctx, "copy", uidArgs{UID: uid, ParentUID: parentUID, Name: name}, &newUID)
	return newUID, err
}

// Trash moves a node and everything in it to the trash.
func (c *Client) Trash(ctx context.Context, uid string) error {
	return c.engine.call(ctx, "trash", uidArgs{UID: uid}, nil)
}

// EmptyTrash permanently deletes everything in the trash.
func (c *Client) EmptyTrash(ctx context.Context) error {
	return c.engine.call(ctx, "emptyTrash", nil, nil)
}

// Upload describes the file to upload.
type Upload struct {
	UID          string    `json:"uid,omitempty"`       // the file to make a new revision of
	ParentUID    string    `json:"parentUid,omitempty"` // or the folder for a new file
	Name         string    `json:"name,omitempty"`      // and its name
	MediaType    string    `json:"mediaType"`
	Size         int64     `json:"size"` // negative if unknown
	Modified     time.Time `json:"modified"`
	ReplaceDraft bool      `json:"replaceDraft"` // replace the unfinished uploads of other clients
}

// Upload uploads a file and returns its UID. It doesn't use in after it
// returned.
func (c *Client) Upload(ctx context.Context, in io.Reader, upload Upload) (uid string, err error) {
	if upload.Size < 0 {
		// The SDK only accepts an empty file if it knows that it is empty
		buffered := bufio.NewReader(in)
		if _, err := buffered.Peek(1); err == io.EOF {
			upload.Size = 0
		}
		in = buffered
	}
	s := &stream{in: in}
	id := c.streams.add(s)
	defer func() {
		c.streams.remove(id)
		s.close()
	}()
	err = c.engine.call(ctx, "upload", struct {
		Upload
		Stream int `json:"stream"`
	}{upload, id}, &uid)
	// The SDK doesn't know that this is why it couldn't read the stream
	if readErr := s.readError(); readErr != nil {
		return "", readErr
	}
	return uid, err
}

// Download returns the content of a file from offset. length is negative to
// read until the end.
//
// The SDK only verifies the signature of files which are read completely.
func (c *Client) Download(ctx context.Context, uid string, offset, length int64) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	id := c.streams.add(&stream{out: pw})
	d := &download{PipeReader: pr, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(d.done)
		defer cancel()
		err := c.engine.call(ctx, "download", struct {
			UID    string `json:"uid"`
			Stream int    `json:"stream"`
			Offset int64  `json:"offset"`
			Length int64  `json:"length"`
		}{uid, id, offset, length}, nil)
		c.streams.remove(id)
		_ = pw.CloseWithError(err)
	}()
	return d
}

// download aborts the operation in JavaScript when closed
type download struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
}

// Close stops the download
func (d *download) Close() error {
	d.cancel()
	err := d.PipeReader.Close()
	<-d.done
	return err
}

// stream is a Go stream which JavaScript uses
type stream struct {
	out *io.PipeWriter

	mu  sync.Mutex // held while using in
	in  io.Reader
	err error
}

var errStreamClosed = errors.New("stream is closed")

func (s *stream) read(size int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.in == nil {
		return nil, errStreamClosed
	}
	buf := make([]byte, size)
	n := 0
	// Not io.ReadFull, as its io.ErrUnexpectedEOF can also be the error of
	// a source that was cut short
	for n < size {
		read, err := s.in.Read(buf[n:])
		n += read
		if err == io.EOF {
			break
		}
		if err != nil {
			s.err = err
			return nil, err
		}
	}
	return buf[:n], nil
}

func (s *stream) readError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// close waits for read to finish and makes it fail from now on
func (s *stream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.in = nil
}

// readOp returns the next size bytes of a stream, or less at the end
func (c *Client) readOp(_ context.Context, request []byte, _ buffers, out *buffers) (any, error) {
	var req struct{ Stream, Size int }
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	s, err := c.streams.get(req.Stream)
	if err != nil {
		return nil, err
	}
	data, err := s.read(req.Size)
	if err != nil {
		return nil, err
	}
	return out.add(data), nil
}

// writeOp writes data to a stream and returns when it is read
func (c *Client) writeOp(_ context.Context, request []byte, in buffers, _ *buffers) (any, error) {
	var req struct {
		Stream int
		Data   *ref
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	s, err := c.streams.get(req.Stream)
	if err != nil {
		return nil, err
	}
	_, err = s.out.Write(in.get(req.Data))
	return nil, err
}
