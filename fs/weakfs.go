package fs

import (
	"reflect"
	"unsafe"
	"weak"
)

// WeakFs holds an Fs without keeping it alive.
//
// An Fs which isn't a pointer can't be held weakly, so it is held
// normally.
type WeakFs struct {
	ptr weak.Pointer[byte]
	typ reflect.Type // the type ptr points to, nil if not held weakly
	f   Fs           // the Fs if it can't be held weakly
}

// NewWeakFs returns a WeakFs holding f, which may be nil.
func NewWeakFs(f Fs) WeakFs {
	if f == nil {
		return WeakFs{}
	}
	v := reflect.ValueOf(f)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Type().Elem().Size() == 0 {
		return WeakFs{f: f}
	}
	return WeakFs{ptr: weak.Make((*byte)(v.UnsafePointer())), typ: v.Type().Elem()}
}

// Value returns the Fs, or nil if it has been garbage collected or
// none was set.
func (w WeakFs) Value() Fs {
	if w.typ == nil {
		return w.f
	}
	ptr := w.ptr.Value()
	if ptr == nil {
		return nil
	}
	return reflect.NewAt(w.typ, unsafe.Pointer(ptr)).Interface().(Fs)
}
