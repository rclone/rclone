package rc

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/filter"
)

// isMap returns true if v's underlying type is a map
func isMap(v any) bool {
	if v == nil {
		return false
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Map
}

// hasOption checks if any options are present in the params
func hasOption(in Params, key string, opt any) bool {
	if _, ok := in[key]; ok {
		return true
	}
	items, err := configstruct.Items(opt)
	if err != nil {
		return false
	}
	for _, item := range items {
		if v, ok := in[item.Name]; ok && !isMap(v) {
			return true
		}
	}
	return false
}

// unshare replaces the slices, maps and pointers v is made of with
// copies so that changing v in place can't change the original.
func unshare(v reflect.Value) {
	if !v.CanSet() {
		return // unexported field so can't be changed by JSON either
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			unshare(v.Field(i))
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(out, v)
		v.Set(out)
		for i := range v.Len() {
			unshare(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		// JSON replaces map values rather than changing them in place
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, key := range v.MapKeys() {
			out.SetMapIndex(key, v.MapIndex(key))
		}
		v.Set(out)
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(v.Elem())
		v.Set(out)
		unshare(v.Elem())
	}
}

// ParseOptions sets opt from the flat parameters in whose names match opt's
// fields, then overlays the nested block under key if present. Every key it
// consumes is deleted from in. Values in the nested block take precedence over
// flat ones. opt must be a pointer to a struct of configstruct-settable fields.
//
// opt may be a shallow copy of another struct, which won't be changed.
//
// It returns an error if the parameters change options which can't be
// set per call, such as those marked Global or Exec in the option block
// registered for opt's type.
func ParseOptions(in Params, key string, opt any) error {
	old := deepCopy(reflect.ValueOf(opt).Elem()).Addr().Interface()
	items, err := configstruct.Items(opt)
	if err != nil {
		return err
	}
	// Unmarshalling JSON reuses the existing slices, maps and pointers
	unshare(reflect.ValueOf(opt).Elem())
	flat := make(map[string]any)
	for _, item := range items {
		if v, ok := in[item.Name]; ok && !isMap(v) {
			flat[item.Name] = v
		}
	}
	if len(flat) > 0 {
		if err := configstruct.SetAny(flat, opt); err != nil {
			return err
		}
		for k := range flat {
			delete(in, k)
		}
	}
	if err := in.GetStructMissingOK(key, opt); err != nil {
		return err
	}
	delete(in, key)
	if err := checkChanged(old, opt, fs.OptionSourceRCConfig); err != nil {
		reflect.ValueOf(opt).Elem().Set(reflect.ValueOf(old).Elem())
		return err
	}
	return nil
}

// CheckParamsUsed returns an error if any parameters remain in the map.
// It formats them as a list of sorted keys for determinism.
func CheckParamsUsed(in Params) error {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return fmt.Errorf("unknown parameters: %s", strings.Join(keys, ", "))
}

// checkChanged returns an error if newOpt changes any options from
// oldOpt which can't be set from source, as found in the option blocks
// registered for their type. oldOpt and newOpt must be pointers to
// structs of the same type.
func checkChanged(oldOpt, newOpt any, source fs.OptionSource) error {
	oldItems, err := configstruct.Items(oldOpt)
	if err != nil {
		return err
	}
	newItems, err := configstruct.Items(newOpt)
	if err != nil {
		return err
	}
	optType := reflect.TypeOf(oldOpt)
	for _, name := range slices.Sorted(maps.Keys(fs.OptionsRegistry)) {
		info := fs.OptionsRegistry[name]
		if reflect.TypeOf(info.Opt) != optType || info.Options == nil {
			continue
		}
		for i, item := range newItems {
			o := info.Options.Get(item.Name)
			if o == nil || sameValue(oldItems[i].Value, item.Value) {
				continue
			}
			value, err := configstruct.InterfaceToString(item.Value)
			if err != nil {
				return err
			}
			if err := o.CheckSource(source, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameValue returns true if a and b are the same option value, counting
// nil and empty slices as the same as JSON makes empty slices.
func sameValue(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	return va.Kind() == reflect.Slice && vb.Kind() == reflect.Slice && va.Len() == 0 && vb.Len() == 0
}

// AddConfig parses any config options from the parameters and returns a new context with the configuration.
func AddConfig(ctx context.Context, in Params) (context.Context, error) {
	if !hasOption(in, "_config", &fs.ConfigInfo{}) {
		return ctx, nil
	}
	parent := fs.GetConfig(ctx)
	ctx, ci := fs.AddConfig(ctx)
	if err := ParseOptions(in, "_config", ci); err != nil {
		return ctx, err
	}
	if err := ci.CheckRC(parent); err != nil {
		return ctx, err
	}
	if err := ci.Check(); err != nil {
		return ctx, err
	}
	return ctx, nil
}

// AddFilter parses any filter options from the parameters and returns a new context with the filter.
func AddFilter(ctx context.Context, in Params) (context.Context, error) {
	if !hasOption(in, "_filter", &filter.Opt) {
		return ctx, nil
	}
	// Copy of the current filter options
	opt := filter.GetConfig(ctx).Opt
	if err := ParseOptions(in, "_filter", &opt); err != nil {
		return ctx, err
	}
	fi, err := filter.NewFilter(&opt)
	if err != nil {
		return ctx, err
	}
	ctx = filter.ReplaceConfig(ctx, fi)
	return ctx, nil
}
