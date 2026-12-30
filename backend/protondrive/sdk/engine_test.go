package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestEngine(t *testing.T) *engine {
	e := newEngine(context.Background())
	require.NoError(t, e.start())
	t.Cleanup(e.close)
	return e
}

// run evaluates source, which must return a string
func run(t *testing.T, e *engine, source string) string {
	var result string
	var err error
	done := make(chan struct{})
	require.True(t, e.post(func() {
		defer close(done)
		value, runErr := e.js.RunString(source)
		if err = runErr; err == nil {
			result = value.String()
		}
	}))
	<-done
	require.NoError(t, err)
	return result
}

func TestHostCall(t *testing.T) {
	e := newTestEngine(t)
	for _, test := range []struct{ source, want string }{
		{`new Uint8Array(__host("utf8Encode", "hé\0")).join()`, "104,195,169,0"},
		{`new Uint8Array(__host("utf8Encode", "\ud800")).join()`, "239,191,189"},
		{`__host("utf8Decode", new Uint8Array([120, 195, 169, 120]).subarray(1, 3), "fatal")`, "é"},
		{`__host("utf8Decode", new Uint8Array([104, 105]).buffer, "fatal")`, "hi"},
		{`__host("utf8Decode", new ArrayBuffer(0), "fatal")`, ""},
		{`__host("utf8Decode", new Uint8Array([255]), "")`, "\uFFFD"},
		{`try { __host("utf8Decode", new Uint8Array([255]), "fatal") } catch (e) { e.message }`, "invalid UTF-8"},
	} {
		assert.Equal(t, test.want, run(t, e, test.source), test.source)
	}
}
