package rc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clearOptionBlock() func() {
	oldOptionBlock := fs.OptionsRegistry
	fs.OptionsRegistry = map[string]fs.OptionsInfo{}
	return func() {
		fs.OptionsRegistry = oldOptionBlock
	}
}

var testInfo = fs.Options{{
	Name:    "string",
	Default: "str",
	Help:    "It is a string",
}, {
	Name:    "int",
	Default: 17,
	Help:    "It is an int",
}}

var testOptions = struct {
	String string
	Int    int
}{
	String: "hello",
	Int:    42,
}

func registerTestOptions() {
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "potato", Opt: &testOptions, Options: testInfo})
}

func registerTestOptionsReload(reload func(context.Context) error) {
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "potato", Opt: &testOptions, Options: testInfo, Reload: reload})
}

func TestAddOption(t *testing.T) {
	defer clearOptionBlock()()
	assert.Equal(t, len(fs.OptionsRegistry), 0)
	registerTestOptions()
	assert.Equal(t, len(fs.OptionsRegistry), 1)
	assert.Equal(t, &testOptions, fs.OptionsRegistry["potato"].Opt)
}

func TestAddOptionReload(t *testing.T) {
	defer clearOptionBlock()()
	assert.Equal(t, len(fs.OptionsRegistry), 0)
	reload := func(ctx context.Context) error { return nil }
	registerTestOptionsReload(reload)
	assert.Equal(t, len(fs.OptionsRegistry), 1)
	assert.Equal(t, &testOptions, fs.OptionsRegistry["potato"].Opt)
	assert.Equal(t, fmt.Sprintf("%p", reload), fmt.Sprintf("%p", fs.OptionsRegistry["potato"].Reload))
}

func TestOptionsBlocks(t *testing.T) {
	defer clearOptionBlock()()
	registerTestOptions()
	call := Calls.Get("options/blocks")
	require.NotNil(t, call)
	in := Params{}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{"options": []string{"potato"}}, out)
}

func TestOptionsGet(t *testing.T) {
	defer clearOptionBlock()()
	registerTestOptions()
	call := Calls.Get("options/get")
	require.NotNil(t, call)
	in := Params{}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{"potato": &testOptions}, out)
	in = Params{"blocks": "sausage,potato,rhubarb"}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{"potato": &testOptions}, out)
	in = Params{"blocks": "sausage"}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{}, out)
}

func TestOptionsGetMarshal(t *testing.T) {
	defer clearOptionBlock()()
	ctx := context.Background()
	ci := fs.GetConfig(ctx)

	// Add some real options
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "main", Opt: ci, Options: nil})
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "rc", Opt: &Opt, Options: nil})

	// get them
	call := Calls.Get("options/get")
	require.NotNil(t, call)
	in := Params{}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)

	// Check that they marshal
	_, err = json.Marshal(out)
	require.NoError(t, err)
}

func TestOptionsInfo(t *testing.T) {
	defer clearOptionBlock()()
	registerTestOptions()
	call := Calls.Get("options/info")
	require.NotNil(t, call)
	in := Params{}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{"potato": testInfo}, out)
	in = Params{"blocks": "sausage,potato,rhubarb"}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{"potato": testInfo}, out)
	in = Params{"blocks": "sausage"}
	out, err = call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, Params{}, out)
}

// TestOptionsInfoNoDuplicates locks in the invariant that the global
// rc OptionsInfo list contains no two entries with the same Name.
// A duplicate is a user-visible bug in `options/info` (a JSON object
// or slice of entries that any client decoding into a map silently
// loses, and any client decoding into a slice surfaces twice).
// Regression guard for commit acda43a74 which removed a duplicate
// metrics_addr entry caused by an overlapping AddPrefix chain.
func TestOptionsInfoNoDuplicates(t *testing.T) {
	seen := map[string]int{}
	for _, o := range OptionsInfo {
		seen[o.Name]++
	}
	for name, n := range seen {
		assert.Equalf(t, 1, n, "rc option %q registered %d times", name, n)
	}
}

func TestOptionsSet(t *testing.T) {
	defer clearOptionBlock()()
	var reloaded int
	registerTestOptionsReload(func(ctx context.Context) error {
		if reloaded > 1 {
			return errors.New("error while reloading")
		}
		reloaded++
		return nil
	})
	call := Calls.Get("options/set")
	require.NotNil(t, call)

	in := Params{
		"potato": Params{
			"Int": 50,
		},
	}
	out, err := call.Fn(context.Background(), in)
	require.NoError(t, err)
	require.Nil(t, out)
	assert.Equal(t, 50, testOptions.Int)
	assert.Equal(t, "str", testOptions.String)
	assert.Equal(t, 2, reloaded)

	// error from reload
	_, err = call.Fn(context.Background(), in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error while reloading")

	// unknown option block
	in = Params{
		"sausage": Params{
			"Int": 50,
		},
	}
	_, err = call.Fn(context.Background(), in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown option block")

	// bad shape
	in = Params{
		"potato": []string{"a", "b"},
	}
	_, err = call.Fn(context.Background(), in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to write options")

	// options which run a program are refused, and nothing is set
	execOptions := struct {
		Command string
	}{}
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "exectest", Opt: &execOptions, Options: fs.Options{{
		Name:    "command",
		Default: "",
		Exec:    true,
	}}})
	for _, key := range []string{"Command", "command"} {
		in = Params{
			"potato":   Params{"Int": 99},
			"exectest": Params{key: "sh"},
		}
		_, err = call.Fn(context.Background(), in)
		assert.ErrorContains(t, err, `"command" runs a program so can't be set with options/set`)
		assert.Equal(t, "", execOptions.Command)
		assert.NotEqual(t, 99, testOptions.Int)
	}

}

// options/set refuses Exec options however their field name is
// spelt, as JSON matches field names with Unicode case folding
func TestOptionsSetExecCaseFold(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	require.False(t, ci.ExecDisable)
	call := Calls.Get("options/set")
	_, err := call.Fn(context.Background(), Params{
		"main": Params{"ExecDiſable": true},
	})
	assert.ErrorContains(t, err, `"exec_disable" runs a program`)
	assert.False(t, ci.ExecDisable)
	ci.ExecDisable = false
}

// options/set accepts the whole main block from options/get with an
// option which can't be set over the rc left unchanged
func TestOptionsSetUnchanged(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	old := *ci
	t.Cleanup(func() { *ci = old })
	ci.MetadataMapper = fs.SpaceSepList{"sh"}
	out, err := Calls.Get("options/get").Fn(context.Background(), Params{"blocks": "main"})
	require.NoError(t, err)
	var main Params
	require.NoError(t, out.GetStruct("main", &main))
	// TODO: an empty BwTimetable doesn't round trip through JSON
	delete(main, "BwLimit")
	delete(main, "BwLimitFile")
	main["Transfers"] = ci.Transfers + 1
	_, err = Calls.Get("options/set").Fn(context.Background(), Params{"main": main})
	require.NoError(t, err)
	assert.Equal(t, old.Transfers+1, ci.Transfers)

	main["MetadataMapper"] = []string{"bash"}
	_, err = Calls.Get("options/set").Fn(context.Background(), Params{"main": main})
	assert.ErrorContains(t, err, `"metadata_mapper" runs a program`)
}

// options/set changes every block or none of them
func TestOptionsSetAllOrNothing(t *testing.T) {
	defer clearOptionBlock()()
	type sliceOptions struct {
		List []string
		Int  int
	}
	var (
		reloadErr    error
		reloads      []string
		potatoList   = []string{"a", "b", "c"}
		sliceOptsVal = sliceOptions{List: potatoList, Int: 1}
	)
	oldTestOptions := testOptions
	t.Cleanup(func() { testOptions = oldTestOptions })
	registerTestOptionsReload(func(ctx context.Context) error {
		reloads = append(reloads, fmt.Sprintf("potato Int=%d", testOptions.Int))
		return nil
	})
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "slice", Opt: &sliceOptsVal, Options: fs.Options{{
		Name:    "list",
		Default: []string{},
	}, {
		Name:    "int",
		Default: 0,
	}}, Reload: func(ctx context.Context) error {
		reloads = append(reloads, fmt.Sprintf("slice Int=%d", sliceOptsVal.Int))
		return reloadErr
	}})
	call := Calls.Get("options/set")
	// Registering sets the defaults, so set the starting values after
	testOptions.String, testOptions.Int = "hello", 1
	sliceOptsVal = sliceOptions{List: potatoList, Int: 1}
	reloads = nil

	unchanged := func(t *testing.T) {
		assert.Equal(t, 1, testOptions.Int)
		assert.Equal(t, "hello", testOptions.String)
		assert.Equal(t, sliceOptions{List: []string{"a", "b", "c"}, Int: 1}, sliceOptsVal)
		// The slice the options had must not have been written to
		assert.Equal(t, []string{"a", "b", "c"}, potatoList)
	}

	t.Run("BadBlock", func(t *testing.T) {
		_, err := call.Fn(context.Background(), Params{
			"potato": Params{"Int": 2},
			"slice":  Params{"List": []string{"x"}, "Int": "not a number"},
		})
		require.Error(t, err)
		unchanged(t)
		assert.Empty(t, reloads)
	})

	t.Run("BadValueInBlock", func(t *testing.T) {
		_, err := call.Fn(context.Background(), Params{
			"potato": Params{"Int": 2, "String": 3},
		})
		require.Error(t, err)
		unchanged(t)
		assert.Empty(t, reloads)
	})

	t.Run("ReloadFails", func(t *testing.T) {
		reloadErr = errors.New("reload failed")
		defer func() { reloadErr = nil }()
		_, err := call.Fn(context.Background(), Params{
			"potato": Params{"Int": 2},
			"slice":  Params{"List": []string{"x"}, "Int": 2},
		})
		require.ErrorContains(t, err, "reload failed")
		unchanged(t)
		// potato is reloaded with the new values, then slice fails,
		// then both are reloaded with the old values
		assert.Equal(t, []string{"potato Int=2", "slice Int=2", "potato Int=1", "slice Int=1"}, reloads)
		reloads = nil
	})

	t.Run("OK", func(t *testing.T) {
		_, err := call.Fn(context.Background(), Params{
			"potato": Params{"Int": 2},
			"slice":  Params{"List": []string{"x"}, "Int": 2},
		})
		require.NoError(t, err)
		assert.Equal(t, 2, testOptions.Int)
		assert.Equal(t, []string{"x"}, sliceOptsVal.List)
		assert.Equal(t, []string{"a", "b", "c"}, potatoList)
		assert.Equal(t, []string{"potato Int=2", "slice Int=2"}, reloads)
	})
}

// options/set checks the main options before changing them
func TestOptionsSetMainCheck(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	require.Empty(t, ci.CompareDest)
	require.Empty(t, ci.CopyDest)
	call := Calls.Get("options/set")
	_, err := call.Fn(context.Background(), Params{
		"main": Params{"CompareDest": []string{"a"}, "CopyDest": []string{"b"}},
	})
	assert.ErrorContains(t, err, "compare-dest")
	assert.Empty(t, ci.CompareDest)
	assert.Empty(t, ci.CopyDest)
}

// options/set can't turn on interactive as the rc has no terminal
func TestOptionsSetInteractive(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	require.False(t, ci.Interactive)
	call := Calls.Get("options/set")
	_, err := call.Fn(context.Background(), Params{
		"main": Params{"Interactive": true},
	})
	assert.ErrorIs(t, err, fs.ErrInteractiveRC)
	assert.False(t, ci.Interactive)
	ci.Interactive = false
}

// options/set can't set a name transform which runs a program
func TestOptionsSetNameTransformCommand(t *testing.T) {
	ci := fs.GetConfig(context.Background())
	require.Empty(t, ci.NameTransform)
	call := Calls.Get("options/set")
	_, err := call.Fn(context.Background(), Params{
		"main": Params{"NameTransform": []string{"all,command=sh"}},
	})
	assert.ErrorContains(t, err, `"all,command=sh" runs a program`)
	assert.Empty(t, ci.NameTransform)
	ci.NameTransform = nil

	// One which doesn't is fine
	_, err = call.Fn(context.Background(), Params{
		"main": Params{"NameTransform": []string{"prefix=x"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"prefix=x"}, ci.NameTransform)
	ci.NameTransform = nil
}

func TestDeepCopy(t *testing.T) {
	type inner struct {
		List []string
	}
	type outer struct {
		Inner  inner
		Map    map[string][]int
		Ptr    *inner
		Nil    []string
		hidden []string
	}
	in := outer{
		Inner:  inner{List: []string{"a"}},
		Map:    map[string][]int{"k": {1}},
		Ptr:    &inner{List: []string{"p"}},
		hidden: []string{"h"},
	}
	out := deepCopy(reflect.ValueOf(in)).Interface().(outer)
	assert.Equal(t, in, out)

	out.Inner.List[0] = "changed"
	out.Map["k"][0] = 2
	out.Map["new"] = nil
	out.Ptr.List[0] = "changed"
	assert.Equal(t, []string{"a"}, in.Inner.List)
	assert.Equal(t, map[string][]int{"k": {1}}, in.Map)
	assert.Equal(t, []string{"p"}, in.Ptr.List)
	assert.Nil(t, out.Nil)
}
