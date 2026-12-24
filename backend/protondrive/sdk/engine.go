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
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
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

// ref takes the place of a value which can't be in JSON
type ref struct {
	Index int `json:"$ref"`
}

// refs holds the values referred to by a JSON message. These are []byte for
// binary data, or a pointer which JavaScript can only hold on to.
type refs []any

// get returns the value r refers to, or nil if there is none
func (v refs) get(r *ref) any {
	if r == nil || r.Index < 0 || r.Index >= len(v) {
		return nil
	}
	return v[r.Index]
}

// bytes returns the binary data r refers to, or nil if there is none
func (v refs) bytes(r *ref) []byte {
	b, _ := v.get(r).([]byte)
	return b
}

// add stores value and returns the reference to it
func (v *refs) add(value any) *ref {
	*v = append(*v, value)
	return &ref{Index: len(*v) - 1}
}

// asyncOp is an operation JavaScript can wait for. It decodes its arguments
// from request and in, and puts what the result refers to in out.
type asyncOp func(ctx context.Context, request []byte, in refs, out *refs) (any, error)

// engine runs the JavaScript bundle.
//
// All JavaScript runs in the goroutine of loop. Other goroutines use post to
// run something there.
type engine struct {
	ctx     context.Context // for the operations started by JavaScript
	cancel  context.CancelFunc
	js      *goja.Runtime
	ops     map[string]asyncOp
	tasks   chan func()
	stopped chan struct{}

	// These are only used in the goroutine of loop
	calls   map[string]chan reply
	cancels map[string]context.CancelFunc
	timers  map[string]*time.Timer

	lastID atomic.Int64 // for calls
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
		js:      goja.New(),
		timers:  map[string]*time.Timer{},
	}
	e.ctx, e.cancel = context.WithCancel(context.WithoutCancel(ctx))
	e.ops["sha256"] = sha256Op
	e.ops["hmacSHA256"] = hmacSHA256Op
	return e
}

// start loads the bundle. The operations must be set up by now.
func (e *engine) start() error {
	if err := e.js.Set("__host", e.hostCall); err != nil {
		return err
	}
	ready := make(chan error)
	go func() {
		_, err := e.js.RunScript("bundle.js", bundle)
		ready <- err
		if err == nil {
			e.loop()
		}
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
		}
	}
}

// close stops the engine, failing the calls in progress
func (e *engine) close() {
	e.cancel()
	<-e.stopped
}

// post runs task in the goroutine that runs JavaScript. It returns false if the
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
	fn, ok := goja.AssertFunction(e.js.Get(name))
	if !ok {
		fs.Errorf(nil, "Proton Drive SDK: %s is missing", name)
		return
	}
	values := make([]goja.Value, len(args))
	for i, arg := range args {
		values[i] = e.toJS(arg)
	}
	if _, err := fn(goja.Undefined(), values...); err != nil {
		fs.Errorf(nil, "Proton Drive SDK: %s: %v", name, err)
	}
}

// toJS converts x, which becomes an ArrayBuffer if it is a []byte. That uses
// the memory of x.
func (e *engine) toJS(x any) goja.Value {
	switch x := x.(type) {
	case nil:
		return goja.Undefined()
	case []byte:
		return e.js.ToValue(e.js.NewArrayBuffer(x))
	}
	return e.js.ToValue(x)
}

// hostCall is the function __host in JavaScript
func (e *engine) hostCall(call goja.FunctionCall) goja.Value {
	args := make([]any, len(call.Arguments))
	for i, arg := range call.Arguments {
		args[i] = arg.Export()
		if buffer, ok := args[i].(goja.ArrayBuffer); ok {
			args[i] = buffer.Bytes()
		}
	}
	result, err := e.host(args)
	if err != nil {
		panic(e.js.NewGoError(err)) // throws it
	}
	return e.toJS(result)
}

// call runs a method of the bridge and decodes its result into result unless
// that is nil. When ctx is cancelled it aborts the method.
func (e *engine) call(ctx context.Context, method string, args, result any) error {
	request, err := json.Marshal(args)
	if err != nil {
		return err
	}
	replies := make(chan reply, 1)
	id := strconv.FormatInt(e.lastID.Add(1), 10)
	if !e.post(func() {
		e.calls[id] = replies
		e.callJS("__call", id, method, string(request))
	}) {
		return errClosed
	}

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

// host implements the operations for hostCall. []byte arguments share their
// memory with JavaScript.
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
		in := refs(args[4:])
		for i, value := range in {
			if b, ok := value.([]byte); ok {
				in[i] = slices.Clone(b)
			}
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
		e.timers[id] = time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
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
		return strings.ToValidUTF8(s, "\uFFFD"), nil
	case "sha1New":
		return sha1.New(), nil
	case "sha1Update":
		_, _ = args[1].(hash.Hash).Write(data(2))
	case "sha1Sum":
		return args[1].(hash.Hash).Sum(nil), nil
	default:
		return nil, fmt.Errorf("unknown host operation %q", op)
	}
	return nil, nil
}

// startOp runs the asynchronous operation op in the background and delivers
// its result to JavaScript.
func (e *engine) startOp(op, id, request string, in refs) error {
	run := e.ops[op]
	if run == nil {
		return fmt.Errorf("unknown asynchronous host operation %q", op)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	e.cancels[id] = cancel
	go func() {
		var out refs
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
		args = append(args, out...)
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
	var netErr networkError
	switch {
	case errors.Is(err, context.Canceled):
		name = "AbortError"
	case errors.As(err, &netErr):
		name = "NetworkError"
	case errors.Is(err, context.DeadlineExceeded):
		name = "TimeoutError"
	}
	b, _ := json.Marshal(map[string]string{"name": name, "message": err.Error()})
	return string(b)
}

func sha256Op(_ context.Context, request []byte, in refs, out *refs) (any, error) {
	var req struct{ Data *ref }
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(in.bytes(req.Data))
	return out.add(sum[:]), nil
}

func hmacSHA256Op(_ context.Context, request []byte, in refs, out *refs) (any, error) {
	var req struct{ Key, Data *ref }
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, in.bytes(req.Key))
	_, _ = mac.Write(in.bytes(req.Data))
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
