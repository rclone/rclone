package rc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type dummyOptions struct {
	StringOpt string   `config:"string_opt"`
	IntOpt    int      `config:"int_opt"`
	BoolOpt   bool     `config:"bool_opt"`
	SliceOpt  []string `config:"slice_opt"`
}

func TestParseOptions(t *testing.T) {
	t.Run("FlatOnly", func(t *testing.T) {
		in := Params{
			"string_opt": "hello",
			"int_opt":    42,
			"bool_opt":   true,
			"slice_opt":  []any{"a", "b"},
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		require.NoError(t, err)
		assert.Equal(t, "hello", opt.StringOpt)
		assert.Equal(t, 42, opt.IntOpt)
		assert.True(t, opt.BoolOpt)
		assert.Equal(t, []string{"a", "b"}, opt.SliceOpt)
		assert.Empty(t, in)
	})

	t.Run("NestedOnly", func(t *testing.T) {
		in := Params{
			"dummy": Params{
				"StringOpt": "nested_hello",
				"IntOpt":    100,
				"BoolOpt":   false,
				"SliceOpt":  []string{"x", "y"},
			},
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		require.NoError(t, err)
		assert.Equal(t, "nested_hello", opt.StringOpt)
		assert.Equal(t, 100, opt.IntOpt)
		assert.False(t, opt.BoolOpt)
		assert.Equal(t, []string{"x", "y"}, opt.SliceOpt)
		assert.Empty(t, in)
	})

	t.Run("BothPrecedence", func(t *testing.T) {
		in := Params{
			"string_opt": "flat_value",
			"int_opt":    42,
			"dummy": Params{
				"StringOpt": "nested_value",
			},
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		require.NoError(t, err)
		assert.Equal(t, "nested_value", opt.StringOpt) // Nested takes precedence
		assert.Equal(t, 42, opt.IntOpt)                // Flat is still parsed
		assert.Empty(t, in)
	})

	t.Run("MapSkip", func(t *testing.T) {
		in := Params{
			"string_opt": Params{"nested_key": "some_value"}, // string_opt matches but value is a map, should be skipped
			"int_opt":    42,
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		require.NoError(t, err)
		assert.Equal(t, "", opt.StringOpt) // skipped
		assert.Equal(t, 42, opt.IntOpt)
		assert.Len(t, in, 1)
		assert.Contains(t, in, "string_opt")
	})

	t.Run("NullErrors", func(t *testing.T) {
		in := Params{
			"string_opt": nil, // string_opt is nil, configstruct should return error
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "interpreting <nil> as string failed")
	})

	t.Run("UnknownLeftBehind", func(t *testing.T) {
		in := Params{
			"string_opt": "value",
			"unknown":    "leftover",
		}
		var opt dummyOptions
		err := ParseOptions(in, "dummy", &opt)
		require.NoError(t, err)
		assert.Equal(t, "value", opt.StringOpt)
		assert.Len(t, in, 1)
		assert.Equal(t, "leftover", in["unknown"])
	})
}

func TestCheckParamsUsed(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		in := Params{}
		err := CheckParamsUsed(in)
		assert.NoError(t, err)
	})

	t.Run("Leftovers", func(t *testing.T) {
		in := Params{
			"z": "last",
			"a": "first",
		}
		err := CheckParamsUsed(in)
		assert.Error(t, err)
		assert.Equal(t, "unknown parameters: a, z", err.Error())
	})
}

// Options in an rc call must only apply to that call
func TestOptionsDontChangeParent(t *testing.T) {
	newParent := func(t *testing.T) (context.Context, *fs.ConfigInfo, *filter.Filter) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.MetadataMapper = fs.SpaceSepList{"mapper", "arg"}
		ci.CaCert = append(make([]string, 0, 4), "ca")
		ci.Headers = []*fs.HTTPOption{{Key: "X-Orig", Value: "1"}}
		opt := filter.Opt
		opt.ExcludeRule = []string{"orig"}
		opt.MetaRules.ExcludeRule = []string{"meta=orig"}
		fi, err := filter.NewFilter(&opt)
		require.NoError(t, err)
		return filter.ReplaceConfig(ctx, fi), ci, fi
	}
	for _, test := range []struct{ name, in string }{
		{"Nested", `{
			"_config": {"MetadataMapper": ["evil", "x"], "CaCert": ["evil", "evil2"], "Headers": [{"Key": "X-Evil", "Value": "2"}]},
			"_filter": {"ExcludeRule": ["evil"], "MetaRules": {"ExcludeRule": ["meta=evil"]}}
		}`},
		{"NestedString", `{
			"_config": "{\"MetadataMapper\": [\"evil\", \"x\"], \"Headers\": [{\"Key\": \"X-Evil\"}]}",
			"_filter": "{\"ExcludeRule\": [\"evil\"], \"MetaRules\": {\"ExcludeRule\": [\"meta=evil\"]}}"
		}`},
		{"Flat", `{"metadata_mapper": "evil x", "exclude": ["evil"], "metadata_exclude": ["meta=evil"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, ci, fi := newParent(t)
			var in Params
			require.NoError(t, json.Unmarshal([]byte(test.in), &in))
			newCtx, err := AddConfig(ctx, in)
			require.NoError(t, err)
			newCtx, err = AddFilter(newCtx, in)
			require.NoError(t, err)

			// Check the options were set in the call
			assert.Equal(t, fs.SpaceSepList{"evil", "x"}, fs.GetConfig(newCtx).MetadataMapper)
			newFilter := filter.GetConfig(newCtx)
			assert.Equal(t, []string{"evil"}, newFilter.Opt.ExcludeRule)
			assert.Equal(t, []string{"meta=evil"}, newFilter.Opt.MetaRules.ExcludeRule)

			// Check the parent is unchanged
			assert.Equal(t, fs.SpaceSepList{"mapper", "arg"}, ci.MetadataMapper)
			assert.Equal(t, []string{"ca", "", "", ""}, ci.CaCert[:4])
			assert.Equal(t, []*fs.HTTPOption{{Key: "X-Orig", Value: "1"}}, ci.Headers)
			assert.Equal(t, []string{"orig"}, fi.Opt.ExcludeRule)
			assert.Equal(t, []string{"meta=orig"}, fi.Opt.MetaRules.ExcludeRule)
		})
	}
}

// AddConfig must check the config it makes, raising counts of zero or
// less to 1 and refusing invalid combinations.
func TestAddConfigCheck(t *testing.T) {
	for _, in := range []Params{
		{"_config": Params{"Transfers": 0, "Checkers": -1, "LowLevelRetries": 0}},
		{"transfers": 0, "checkers": -1, "low_level_retries": 0},
	} {
		ctx, err := AddConfig(context.Background(), in)
		require.NoError(t, err)
		ci := fs.GetConfig(ctx)
		assert.Equal(t, 1, ci.Transfers)
		assert.Equal(t, 1, ci.Checkers)
		assert.Equal(t, 1, ci.LowLevelRetries)
	}

	_, err := AddConfig(context.Background(), Params{"_config": Params{"CompareDest": []string{"a:"}, "CopyDest": []string{"b:"}}})
	assert.ErrorContains(t, err, "compare-dest")
}
