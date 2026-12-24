//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

// Package quickjs is a minimal binding to the cgo-free QuickJS engine.
//
// It only does what is needed to host a JavaScript bundle: evaluate source,
// call global functions, run pending jobs and expose a single Go function
// which can exchange strings and binary data with JavaScript.
package quickjs

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"modernc.org/libc"
	lib "modernc.org/libquickjs"
)

const valueSize = unsafe.Sizeof(*(*lib.TJSValue)(nil))

// maxStackSlots limits JavaScript recursion. It is well below the depth
// where the Go stack would overflow, which can't be recovered from.
const maxStackSlots = 5000

// Error is an exception thrown by JavaScript.
type Error struct {
	Message string
	Stack   string
}

// Error satisfies the error interface
func (e *Error) Error() string {
	return e.Message
}

// HostFunc is called by JavaScript through the global function set by New.
//
// args are string or []byte. The []byte arguments alias JavaScript memory so
// must not be used after the function returns. The result can be nil, a
// string or a []byte.
type HostFunc func(args []any) (any, error)

// VM is a JavaScript engine. It isn't safe for concurrent use.
type VM struct {
	tls       *libc.TLS
	rt        uintptr
	ctx       uintptr
	scratch   uintptr // room for two size_t
	undefined lib.TJSValue
	exception lib.TJSValue
	host      HostFunc
}

// vms finds the VM from the context in callbacks from the engine
var vms sync.Map

// New creates a VM with host available as the global function hostName.
func New(hostName string, host HostFunc) (*VM, error) {
	vm := &VM{tls: libc.NewTLS(), host: host}
	vm.rt = lib.XJS_NewRuntime(vm.tls)
	if vm.rt == 0 {
		vm.tls.Close()
		return nil, errors.New("failed to create JavaScript runtime")
	}
	lib.XJS_SetMaxStackSize(vm.tls, vm.rt, maxStackSlots)
	vm.ctx = lib.XJS_NewContext(vm.tls, vm.rt)
	if vm.ctx == 0 {
		lib.XJS_FreeRuntime(vm.tls, vm.rt)
		vm.tls.Close()
		return nil, errors.New("failed to create JavaScript context")
	}
	vm.scratch = libc.Xcalloc(vm.tls, 2, libc.Tsize_t(unsafe.Sizeof(lib.Tsize_t(0))))
	vms.Store(vm.ctx, vm)

	// These are constants in C, but how they are represented depends on
	// the platform, so get them from the engine.
	name := vm.cString("undefined")
	vm.undefined = lib.XJS_GetPropertyStr(vm.tls, vm.ctx, vm.global(), name)
	libc.Xfree(vm.tls, name)
	vm.exception = lib.XJS_Throw(vm.tls, vm.ctx, vm.undefined)
	_ = lib.XJS_GetException(vm.tls, vm.ctx)

	name = vm.cString(hostName)
	defer libc.Xfree(vm.tls, name)
	fn := lib.XJS_NewCFunction2(vm.tls, vm.ctx, funcPointer(callHost), name, 1, lib.EJS_CFUNC_generic, 0)
	lib.XJS_SetPropertyStr(vm.tls, vm.ctx, vm.global(), name, fn)
	return vm, nil
}

// Close frees the VM.
func (vm *VM) Close() {
	vms.Delete(vm.ctx)
	libc.Xfree(vm.tls, vm.scratch)
	lib.XJS_FreeContext(vm.tls, vm.ctx)
	lib.XJS_FreeRuntime(vm.tls, vm.rt)
	vm.tls.Close()
}

// Eval runs source as a global script, ignoring the result.
func (vm *VM) Eval(fileName, source string) error {
	src, name := vm.cString(source), vm.cString(fileName)
	defer libc.Xfree(vm.tls, src)
	defer libc.Xfree(vm.tls, name)
	v := lib.XJS_Eval(vm.tls, vm.ctx, src, lib.Tsize_t(len(source)), name, lib.MJS_EVAL_TYPE_GLOBAL)
	if v == vm.exception {
		return vm.takeException()
	}
	vm.free(v)
	return nil
}

// Call calls the global function name, ignoring the result. args can be nil,
// string or []byte, which JavaScript receives as an ArrayBuffer.
func (vm *VM) Call(name string, args ...any) error {
	cName := vm.cString(name)
	defer libc.Xfree(vm.tls, cName)
	fn := lib.XJS_GetPropertyStr(vm.tls, vm.ctx, vm.global(), cName)
	defer vm.free(fn)

	argv := libc.Xcalloc(vm.tls, libc.Tsize_t(len(args)+1), libc.Tsize_t(valueSize))
	defer libc.Xfree(vm.tls, argv)
	values := unsafe.Slice((*lib.TJSValue)(pointer(argv)), len(args)+1)
	for i := range args {
		v, err := vm.toJS(args[i])
		if err != nil {
			return err
		}
		values[i] = v
		defer vm.free(v)
	}
	v := lib.XJS_Call(vm.tls, vm.ctx, fn, vm.undefined, int32(len(args)), argv)
	if v == vm.exception {
		return vm.takeException()
	}
	vm.free(v)
	return nil
}

// RunJobs runs promise reactions until there are none left.
func (vm *VM) RunJobs() error {
	for {
		switch n := lib.XJS_ExecutePendingJob(vm.tls, vm.rt, vm.scratch); {
		case n == 0:
			return nil
		case n < 0:
			return vm.takeException()
		}
	}
}

// callHost is called by the engine with the signature of a JSCFunction.
func callHost(tls *libc.TLS, ctx uintptr, this lib.TJSValue, argc int32, argv uintptr) (result lib.TJSValue) {
	v, _ := vms.Load(ctx)
	vm := v.(*VM)
	defer func() {
		// A panic must not unwind through the engine
		if r := recover(); r != nil {
			result = vm.throw(fmt.Errorf("panic: %v", r))
		}
	}()
	args := make([]any, argc)
	for i, v := range unsafe.Slice((*lib.TJSValue)(pointer(argv)), argc) {
		if b, ok := vm.bytes(v); ok {
			args[i] = b
			continue
		}
		s, err := vm.string(v)
		if err != nil {
			return vm.throw(err)
		}
		args[i] = s
	}
	out, err := vm.host(args)
	if err != nil {
		return vm.throw(err)
	}
	result, err = vm.toJS(out)
	if err != nil {
		return vm.throw(err)
	}
	return result
}

// throw raises err in JavaScript
func (vm *VM) throw(err error) lib.TJSValue {
	e := lib.XJS_NewError(vm.tls, vm.ctx)
	name := vm.cString("message")
	defer libc.Xfree(vm.tls, name)
	lib.XJS_SetPropertyStr(vm.tls, vm.ctx, e, name, vm.newString(err.Error()))
	return lib.XJS_Throw(vm.tls, vm.ctx, e)
}

// takeException clears the pending exception and returns it
func (vm *VM) takeException() error {
	e := lib.XJS_GetException(vm.tls, vm.ctx)
	defer vm.free(e)
	message, err := vm.string(e)
	if err != nil {
		message = "unknown JavaScript exception"
	}
	name := vm.cString("stack")
	defer libc.Xfree(vm.tls, name)
	stackValue := lib.XJS_GetPropertyStr(vm.tls, vm.ctx, e, name)
	defer vm.free(stackValue)
	stack, _ := vm.string(stackValue)
	return &Error{Message: message, Stack: stack}
}

// string converts v to a string
func (vm *VM) string(v lib.TJSValue) (string, error) {
	p := lib.XJS_ToCStringLen2(vm.tls, vm.ctx, vm.scratch, v, 0)
	if p == 0 {
		vm.free(lib.XJS_GetException(vm.tls, vm.ctx))
		return "", errors.New("value can't be converted to a string")
	}
	defer lib.XJS_FreeCString(vm.tls, vm.ctx, p)
	return string(libc.GoBytes(p, int(vm.sizes()[0]))), nil
}

// bytes returns the memory of v if it is an ArrayBuffer or a typed array
func (vm *VM) bytes(v lib.TJSValue) ([]byte, bool) {
	// The functions below raise an expensive exception for other types
	if lib.XJS_GetClassID(vm.tls, v) == lib.MJS_INVALID_CLASS_ID {
		return nil, false
	}
	offsetPtr, lengthPtr := vm.scratch, vm.scratch+unsafe.Sizeof(lib.Tsize_t(0))
	offset, length := 0, -1
	buffer := lib.XJS_GetTypedArrayBuffer(vm.tls, vm.ctx, v, offsetPtr, lengthPtr, 0)
	if buffer == vm.exception {
		vm.free(lib.XJS_GetException(vm.tls, vm.ctx))
		buffer = lib.XDupValue(vm.tls, vm.ctx, v)
	} else {
		offset, length = int(vm.sizes()[0]), int(vm.sizes()[1])
	}
	defer vm.free(buffer) // v keeps the memory alive
	p := lib.XJS_GetArrayBuffer(vm.tls, vm.ctx, vm.scratch, buffer)
	if p == 0 {
		vm.free(lib.XJS_GetException(vm.tls, vm.ctx))
		return nil, length == 0
	}
	if length < 0 {
		length = int(vm.sizes()[0])
	}
	return libc.GoBytes(p+uintptr(offset), length), true
}

// toJS converts nil, string and []byte to a JavaScript value
func (vm *VM) toJS(x any) (v lib.TJSValue, err error) {
	switch x := x.(type) {
	case nil:
		return vm.undefined, nil
	case string:
		v = vm.newString(x)
	case []byte:
		// Without a source this makes a zeroed buffer. Copying in Go keeps
		// the C code from using a pointer to Go memory.
		v = lib.XJS_NewArrayBufferCopy(vm.tls, vm.ctx, 0, lib.Tsize_t(len(x)))
		if v != vm.exception && len(x) > 0 {
			p := lib.XJS_GetArrayBuffer(vm.tls, vm.ctx, vm.scratch, v)
			copy(unsafe.Slice((*byte)(pointer(p)), len(x)), x)
		}
	default:
		return v, fmt.Errorf("can't convert %T to JavaScript", x)
	}
	if v == vm.exception {
		return v, vm.takeException()
	}
	return v, nil
}

func (vm *VM) newString(s string) lib.TJSValue {
	s = strings.ToValidUTF8(s, "\uFFFD")
	p := vm.cString(s)
	defer libc.Xfree(vm.tls, p)
	return lib.XJS_NewStringLen(vm.tls, vm.ctx, p, lib.Tsize_t(len(s)))
}

// global returns the global object, which the context keeps alive
func (vm *VM) global() lib.TJSValue {
	v := lib.XJS_GetGlobalObject(vm.tls, vm.ctx)
	vm.free(v)
	return v
}

func (vm *VM) free(v lib.TJSValue) {
	lib.XFreeValue(vm.tls, vm.ctx, v)
}

func (vm *VM) sizes() []lib.Tsize_t {
	return unsafe.Slice((*lib.Tsize_t)(pointer(vm.scratch)), 2)
}

func (vm *VM) cString(s string) uintptr {
	p, err := libc.CString(s)
	if err != nil {
		panic(err) // out of memory
	}
	return p
}

// pointer converts an address in C memory, which the garbage collector
// doesn't manage, to a pointer.
func pointer(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// funcPointer returns f in the form libc uses for C function pointers.
func funcPointer(f any) uintptr {
	return (*[2]uintptr)(unsafe.Pointer(&f))[1]
}
