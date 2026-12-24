//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package sdk

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	_ "embed" // for the bundle
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rclone/rclone/backend/protondrive/quickjs"
	"github.com/rclone/rclone/fs"
)

// bundle is built from the sources in js.
//
//go:embed bundle.js
var bundle string

// abortTimeout is how long to wait for JavaScript to clean up, for example
// to delete the draft of an upload, after the context is cancelled.
const abortTimeout = 10 * time.Second

var errClosed = errors.New("proton drive client is closed")

// ref takes the place of binary data in JSON
type ref struct {
	Index int `json:"$bytes"`
}

// buffers holds the binary data referred to by a JSON message
type buffers [][]byte

// get returns the data r refers to, or nil if r is nil
func (b buffers) get(r *ref) []byte {
	if r == nil || r.Index < 0 || r.Index >= len(b) {
		return nil
	}
	return b[r.Index]
}

// add stores data and returns the reference to it
func (b *buffers) add(data []byte) *ref {
	*b = append(*b, data)
	return &ref{Index: len(*b) - 1}
}

// asyncOp is an operation JavaScript can wait for. It decodes its arguments
// from request and in, and puts binary data for the result in out.
type asyncOp func(ctx context.Context, request []byte, in buffers, out *buffers) (any, error)

// engine runs the JavaScript bundle.
//
// All JavaScript runs in the goroutine of loop. Other goroutines use post to
// run something there.
type engine struct {
	ctx     context.Context // for the operations started by JavaScript
	cancel  context.CancelFunc
	vm      *quickjs.VM
	ops     map[string]asyncOp
	tasks   chan func()
	stopped chan struct{}

	// These are only used in the goroutine of loop
	calls   map[string]chan reply
	lastID  int
	cancels map[string]context.CancelFunc
	timers  map[string]*time.Timer
	sha1s   map[string]hash.Hash

	freeKey  func(id int)
	maxTimer time.Duration // if not 0
}

// reply is the result of calling JavaScript
type reply struct {
	err  string
	json string
}

func newEngine(ctx context.Context) *engine {
	e := &engine{
		ops:     map[string]asyncOp{},
		tasks:   make(chan func()),
		stopped: make(chan struct{}),
		calls:   map[string]chan reply{},
		cancels: map[string]context.CancelFunc{},
		timers:  map[string]*time.Timer{},
		sha1s:   map[string]hash.Hash{},
	}
	e.ctx, e.cancel = context.WithCancel(context.WithoutCancel(ctx))
	e.ops["sha256"] = sha256Op
	e.ops["hmacSHA256"] = hmacSHA256Op
	return e
}

// start loads the bundle. The operations must be set up by now.
func (e *engine) start() error {
	vm, err := quickjs.New("__host", e.host)
	if err != nil {
		return err
	}
	e.vm = vm
	ready := make(chan error)
	go func() {
		err := vm.Eval("bundle.js", bundle)
		if err == nil {
			err = vm.RunJobs()
		}
		ready <- err
		if err == nil {
			e.loop()
		}
		vm.Close()
		close(e.stopped)
	}()
	return <-ready
}

// loop runs tasks until the engine is closed
func (e *engine) loop() {
	for {
		select {
		case <-e.ctx.Done():
			for _, timer := range e.timers {
				timer.Stop()
			}
			return
		case task := <-e.tasks:
			task()
			if err := e.vm.RunJobs(); err != nil {
				fs.Errorf(nil, "Proton Drive SDK: %v", err)
			}
		}
	}
}

// close stops the engine, failing the calls in progress
func (e *engine) close() {
	e.cancel()
	<-e.stopped
}

// post runs task in the goroutine that owns the VM. It returns false if the
// engine is closed.
func (e *engine) post(task func()) bool {
	select {
	case e.tasks <- task:
		return true
	case <-e.ctx.Done():
		return false
	}
}

// callJS calls a global function, which must handle its errors
func (e *engine) callJS(name string, args ...any) {
	if err := e.vm.Call(name, args...); err != nil {
		fs.Errorf(nil, "Proton Drive SDK: %s: %v", name, err)
	}
}

// call runs a method of the bridge and decodes its result into result unless
// that is nil. When ctx is cancelled it aborts the method.
func (e *engine) call(ctx context.Context, method string, args, result any) error {
	request, err := json.Marshal(args)
	if err != nil {
		return err
	}
	replies := make(chan reply, 1)
	var id string
	started := make(chan struct{})
	if !e.post(func() {
		e.lastID++
		id = strconv.Itoa(e.lastID)
		close(started)
		e.calls[id] = replies
		e.callJS("__call", id, method, string(request))
	}) {
		return errClosed
	}
	<-started

	var res reply
	select {
	case res = <-replies:
	case <-e.ctx.Done():
		return errClosed
	case <-ctx.Done():
		e.post(func() { e.callJS("__abort", id) })
		select {
		case <-replies:
		case <-e.ctx.Done():
		case <-time.After(abortTimeout):
			fs.Debugf(nil, "Proton Drive SDK: %s didn't finish after it was aborted", method)
		}
		return ctx.Err()
	}
	if res.err != "" {
		return newError(res.err)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(res.json), result); err != nil {
		return fmt.Errorf("failed to decode result of %s: %w", method, err)
	}
	return nil
}

// host implements the function JavaScript uses to call Go
func (e *engine) host(args []any) (any, error) {
	str := func(i int) string {
		s, _ := args[i].(string)
		return s
	}
	data := func(i int) []byte {
		b, _ := args[i].([]byte)
		return b
	}
	switch op := str(0); op {
	case "async":
		in := make(buffers, 0, len(args)-4)
		for i := 4; i < len(args); i++ {
			in = append(in, slices.Clone(data(i)))
		}
		return nil, e.startOp(str(1), str(2), str(3), in)
	case "cancel":
		if cancel := e.cancels[str(1)]; cancel != nil {
			cancel()
		}
	case "reply":
		res := reply{err: str(2), json: str(3)}
		if replies := e.calls[str(1)]; replies != nil {
			delete(e.calls, str(1))
			replies <- res
		}
	case "setTimeout":
		id := str(1)
		ms, err := strconv.Atoi(str(2))
		if err != nil {
			return nil, err
		}
		delay := time.Duration(ms) * time.Millisecond
		if e.maxTimer != 0 {
			delay = min(delay, e.maxTimer)
		}
		e.timers[id] = time.AfterFunc(delay, func() {
			e.post(func() {
				delete(e.timers, id)
				e.callJS("__timer", id)
			})
		})
	case "clearTimeout":
		if timer := e.timers[str(1)]; timer != nil {
			timer.Stop()
			delete(e.timers, str(1))
		}
	case "log":
		logJS(str(1), str(2))
	case "random":
		n, err := strconv.Atoi(str(1))
		if err != nil {
			return nil, err
		}
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return b, nil
	case "utf8Encode":
		return []byte(str(1)), nil
	case "utf8Decode":
		s := strings.TrimPrefix(string(data(1)), "\uFEFF")
		if str(2) == "fatal" && !utf8.ValidString(s) {
			return nil, errors.New("invalid UTF-8")
		}
		return s, nil
	case "sha1New":
		e.lastID++
		id := strconv.Itoa(e.lastID)
		e.sha1s[id] = sha1.New()
		return id, nil
	case "sha1Update":
		_, _ = e.sha1s[str(1)].Write(data(2))
	case "sha1Sum":
		return e.sha1s[str(1)].Sum(nil), nil
	case "sha1Free":
		delete(e.sha1s, str(1))
	case "keyFree":
		id, err := strconv.Atoi(str(1))
		if err != nil {
			return nil, err
		}
		e.freeKey(id)
	default:
		return nil, fmt.Errorf("unknown host operation %q", op)
	}
	return nil, nil
}

// startOp runs the asynchronous operation op in the background and delivers
// its result to JavaScript.
func (e *engine) startOp(op, id, request string, in buffers) error {
	run := e.ops[op]
	if run == nil {
		return fmt.Errorf("unknown asynchronous host operation %q", op)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	e.cancels[id] = cancel
	go func() {
		var out buffers
		var response []byte
		result, err := run(ctx, []byte(request), in, &out)
		if err == nil {
			response, err = json.Marshal(result)
		}
		args := []any{id, "", string(response)}
		if err != nil {
			args[1] = encodeError(err)
			out = nil
		}
		for _, b := range out {
			args = append(args, b)
		}
		e.post(func() {
			cancel()
			delete(e.cancels, id)
			e.callJS("__deliver", args...)
		})
	}()
	return nil
}

func logJS(level, message string) {
	message = "Proton Drive SDK: " + message
	switch level {
	case "debug":
		fs.Debugf(nil, "%s", message)
	case "notice":
		fs.Logf(nil, "%s", message)
	default:
		fs.Infof(nil, "%s", message)
	}
}

// encodeError converts err to what __deliver takes
func encodeError(err error) string {
	name := "Error"
	var named interface{ jsName() string }
	switch {
	case errors.As(err, &named):
		name = named.jsName()
	case errors.Is(err, context.Canceled):
		name = "AbortError"
	case errors.Is(err, context.DeadlineExceeded):
		name = "TimeoutError"
	}
	b, _ := json.Marshal(map[string]string{"name": name, "message": err.Error()})
	return string(b)
}

func sha256Op(_ context.Context, request []byte, in buffers, out *buffers) (any, error) {
	var req struct{ Data *ref }
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(in.get(req.Data))
	return out.add(sum[:]), nil
}

func hmacSHA256Op(_ context.Context, request []byte, in buffers, out *buffers) (any, error) {
	var req struct{ Key, Data *ref }
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, in.get(req.Key))
	_, _ = mac.Write(in.get(req.Data))
	return out.add(mac.Sum(nil)), nil
}

// registry gives out IDs for Go values used by JavaScript
type registry[T any] struct {
	mu     sync.Mutex
	lastID int
	items  map[int]T
}

func (r *registry[T]) add(item T) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.items == nil {
		r.items = map[int]T{}
	}
	r.lastID++
	r.items[r.lastID] = item
	return r.lastID
}

func (r *registry[T]) get(id int) (item T, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.items[id]
	if !ok {
		return item, fmt.Errorf("unknown %T %d", item, id)
	}
	return item, nil
}

func (r *registry[T]) remove(id int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, id)
}
