// Implement config options reading and writing
//
// This is done here rather than in fs/fs.go so we don't cause a circular dependency

package rc

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
)

func init() {
	Add(Call{
		Path:  "options/blocks",
		Fn:    rcOptionsBlocks,
		Title: "List all the option blocks",
		Help: `Returns:
- options - a list of the options block names`,
	})
}

// Show the list of all the option blocks
func rcOptionsBlocks(ctx context.Context, in Params) (out Params, err error) {
	options := []string{}
	for _, opt := range fs.OptionsRegistry {
		options = append(options, opt.Name)
	}
	out = make(Params)
	out["options"] = options
	return out, nil
}

func init() {
	Add(Call{
		Path:  "options/get",
		Fn:    rcOptionsGet,
		Title: "Get all the global options",
		Help: `Returns an object where keys are option block names and values are an
object with the current option values in.

Parameters:

- blocks: optional string of comma separated blocks to include
    - all are included if this is missing or ""

Note that these are the global options which are unaffected by use of
the _config and _filter parameters. If you wish to read the parameters
set in _config or _filter use options/local.

This shows the internal names of the option within rclone which should
map to the external options very easily with a few exceptions.
`,
	})
}

// Filter the blocks according to name
func filterBlocks(in Params, f func(oi fs.OptionsInfo)) (err error) {
	blocksStr, err := in.GetString("blocks")
	if err != nil && !IsErrParamNotFound(err) {
		return err
	}
	blocks := map[string]struct{}{}
	for name := range strings.SplitSeq(blocksStr, ",") {
		if name != "" {
			blocks[name] = struct{}{}
		}
	}
	for _, oi := range fs.OptionsRegistry {
		if _, found := blocks[oi.Name]; found || len(blocks) == 0 {
			f(oi)
		}
	}
	return nil
}

// Show the list of all the option blocks
func rcOptionsGet(ctx context.Context, in Params) (out Params, err error) {
	out = make(Params)
	err = filterBlocks(in, func(oi fs.OptionsInfo) {
		out[oi.Name] = oi.Opt
	})
	return out, err
}

func init() {
	Add(Call{
		Path:  "options/info",
		Fn:    rcOptionsInfo,
		Title: "Get info about all the global options",
		Help: `Returns an object where keys are option block names and values are an
array of objects with info about each options.

Parameters:

- blocks: optional string of comma separated blocks to include
    - all are included if this is missing or ""

These objects are in the same format as returned by "config/providers". They are
described in the [option blocks](#option-blocks) section.
`,
	})
}

// Show the info of all the option blocks
func rcOptionsInfo(ctx context.Context, in Params) (out Params, err error) {
	out = make(Params)
	err = filterBlocks(in, func(oi fs.OptionsInfo) {
		out[oi.Name] = oi.Options
	})
	return out, err
}

func init() {
	Add(Call{
		Path:  "options/local",
		Fn:    rcOptionsLocal,
		Title: "Get the currently active config for this call",
		Help: `Returns an object with the keys "config" and "filter".
The "config" key contains the local config and the "filter" key contains
the local filters.

Note that these are the local options specific to this rc call. If
_config was not supplied then they will be the global options.
Likewise with "_filter".

This call is mostly useful for seeing if _config and _filter passing
is working.

This shows the internal names of the option within rclone which should
map to the external options very easily with a few exceptions.
`,
	})
}

// Show the current config
func rcOptionsLocal(ctx context.Context, in Params) (out Params, err error) {
	out = make(Params)
	out["config"] = fs.GetConfig(ctx)
	out["filter"] = filter.GetConfig(ctx).Opt
	return out, nil
}

func init() {
	Add(Call{
		Path:  "options/set",
		Fn:    rcOptionsSet,
		Title: "Set an option",
		Help: `Parameters:

- option block name containing an object with
  - key: value

Repeated as often as required.

Only supply the options you wish to change.  If an option is unknown
it will be silently ignored.  Not all options will have an effect when
changed like this:

- Some take effect at once, eg LogLevel, BwLimit, TPSLimit and
  FsCacheExpireDuration in the main block.
- Most are read when an operation starts or a remote is created, so
  they only affect operations started or remotes created after the
  change, eg HTTPProxy and Timeout in the main block. Use
  fscache/clear to remove remotes already created.
- Some are only read once, eg MaxBufferMemory and UseMmap in the main
  block, so changing them has no effect until rclone is restarted.

The options are changed all together or not at all. If a value is
invalid or a block fails to reload, the call returns an error and no
options are changed.

Options marked Exec in options/info, which are programs rclone runs,
can't be changed with this call, though the current value can be sent
back unchanged, nor can a name_transform entry which uses command= to
run a program, unless --exec-allow allows the program. Nor can interactive be turned on, as the rc
has no terminal to ask its questions on.

For example:

This sets DEBUG level logs (-vv) (these can be set by number or string)

    rclone rc options/set --json '{"main": {"LogLevel": "DEBUG"}}'
    rclone rc options/set --json '{"main": {"LogLevel": 8}}'

And this sets INFO level logs (-v)

    rclone rc options/set --json '{"main": {"LogLevel": "INFO"}}'

And this sets NOTICE level logs (normal without -v)

    rclone rc options/set --json '{"main": {"LogLevel": "NOTICE"}}'
`,
	})
}

// Set an option in an option block
func rcOptionsSet(ctx context.Context, in Params) (out Params, err error) {
	// Parse every block into a copy of its options so a bad value
	// changes nothing. Do them in order so errors are repeatable.
	names := slices.Sorted(maps.Keys(in))
	newOpts := make([]reflect.Value, len(names))
	for i, name := range names {
		opt, ok := fs.OptionsRegistry[name]
		if !ok {
			return nil, fmt.Errorf("unknown option block %q", name)
		}
		newOpt := deepCopy(reflect.ValueOf(opt.Opt).Elem())
		err := Reshape(newOpt.Addr().Interface(), in[name])
		if err != nil {
			return nil, fmt.Errorf("failed to write options from block %q: %w", name, err)
		}
		err = checkChanged(opt.Opt, newOpt.Addr().Interface(), fs.OptionSourceRCOptionsSet)
		if err != nil {
			return nil, fmt.Errorf("can't set options in block %q: %w", name, err)
		}
		if ci, ok := newOpt.Addr().Interface().(*fs.ConfigInfo); ok {
			if err := ci.CheckRC(opt.Opt.(*fs.ConfigInfo)); err != nil {
				return nil, err
			}
			err = ci.Check()
			if err != nil {
				return nil, fmt.Errorf("failed to check options from block %q: %w", name, err)
			}
		}
		newOpts[i] = newOpt
	}

	// Apply them all, keeping the old values
	oldOpts := make([]reflect.Value, len(names))
	for i, name := range names {
		live := reflect.ValueOf(fs.OptionsRegistry[name].Opt).Elem()
		oldOpts[i] = deepCopy(live)
		live.Set(newOpts[i])
	}

	// Reload them, putting every block back if one fails
	for i, name := range names {
		reload := fs.OptionsRegistry[name].Reload
		if reload == nil {
			continue
		}
		err = reload(ctx)
		if err != nil {
			for j, oldName := range names {
				reflect.ValueOf(fs.OptionsRegistry[oldName].Opt).Elem().Set(oldOpts[j])
			}
			for _, oldName := range names[:i+1] {
				if oldReload := fs.OptionsRegistry[oldName].Reload; oldReload != nil {
					if reloadErr := oldReload(ctx); reloadErr != nil {
						fs.Errorf(nil, "options/set: failed to reload old options from block %q: %v", oldName, reloadErr)
					}
				}
			}
			return nil, fmt.Errorf("failed to reload options from block %q: %w", name, err)
		}
	}
	return out, nil
}

// deepCopy returns a copy of v which shares no slices, maps or
// pointers with it, so the copy can be changed without changing v.
//
// Unexported fields are copied but not deep copied.
func deepCopy(v reflect.Value) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	deepCopyFixup(out)
	return out
}

// deepCopyFixup replaces the slices, maps and pointers in the settable
// value v with copies.
func deepCopyFixup(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if field := v.Field(i); field.CanSet() {
				deepCopyFixup(field)
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			n.Index(i).Set(deepCopy(v.Index(i)))
		}
		v.Set(n)
	case reflect.Array:
		for i := range v.Len() {
			deepCopyFixup(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		n := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			n.SetMapIndex(iter.Key(), deepCopy(iter.Value()))
		}
		v.Set(n)
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		n := reflect.New(v.Type().Elem())
		n.Elem().Set(deepCopy(v.Elem()))
		v.Set(n)
	}
}
