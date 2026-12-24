//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package quickjs

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestVM(t testing.TB, host HostFunc) *VM {
	vm, err := New("host", host)
	require.NoError(t, err)
	t.Cleanup(vm.Close)
	return vm
}

func TestHostCall(t *testing.T) {
	var got []any
	vm := newTestVM(t, func(args []any) (any, error) {
		for _, arg := range args {
			if b, ok := arg.([]byte); ok {
				arg = bytes.Clone(b)
			}
			got = append(got, arg)
		}
		return []byte{1, 2, 3}, nil
	})
	require.NoError(t, vm.Eval("test.js", `
		const r = host("héllo\0x", new Uint8Array([9, 8, 7, 6]).subarray(1, 3), new ArrayBuffer(0), new Uint8Array(0), 42);
		if (!(r instanceof ArrayBuffer) || new Uint8Array(r).join() !== "1,2,3") throw new Error("bad result");
	`))
	assert.Equal(t, []any{"héllo\x00x", []byte{8, 7}, []byte(nil), []byte(nil), "42"}, normalize(got))
}

func normalize(args []any) []any {
	for i, arg := range args {
		if b, ok := arg.([]byte); ok && len(b) == 0 {
			args[i] = []byte(nil)
		}
	}
	return args
}

func TestErrors(t *testing.T) {
	vm := newTestVM(t, func(args []any) (any, error) {
		if args[0] == "panic" {
			panic("oh no")
		}
		return nil, errors.New("host failed")
	})
	for _, test := range []struct{ source, want string }{
		{`throw new TypeError("boom")`, "TypeError: boom"},
		{`host("error")`, "Error: host failed"},
		{`host("panic")`, "Error: panic: oh no"},
		{`(function f() { f() })()`, "InternalError: stack overflow"},
		{`syntax error`, "SyntaxError"},
	} {
		err := vm.Eval("test.js", test.source)
		require.Error(t, err, test.source)
		assert.Contains(t, err.Error(), test.want)
	}
	require.NoError(t, vm.Eval("test.js", `try { host("error") } catch (e) { if (e.message !== "host failed") throw e }`))
}

func TestCallAndJobs(t *testing.T) {
	var got string
	vm := newTestVM(t, func(args []any) (any, error) {
		got = args[0].(string)
		return nil, nil
	})
	require.NoError(t, vm.Eval("test.js", `
		async function f(s, b, u) { await null; host(s + new Uint8Array(b).length + u) }
	`))
	require.NoError(t, vm.Call("f", "len", make([]byte, 5), nil))
	assert.Equal(t, "", got)
	require.NoError(t, vm.RunJobs())
	assert.Equal(t, "len5undefined", got)
	assert.ErrorContains(t, vm.Call("missing"), "not a function")
}

func BenchmarkBlockRoundTrip(b *testing.B) {
	block := []byte(strings.Repeat("x", 4<<20))
	vm := newTestVM(b, func(args []any) (any, error) {
		return bytes.Clone(args[0].([]byte)), nil
	})
	require.NoError(b, vm.Eval("test.js", `function f(b) { host(b) }`))
	b.SetBytes(int64(len(block)))
	for b.Loop() {
		require.NoError(b, vm.Call("f", block))
	}
}
