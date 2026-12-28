package all_test

import (
	"go/ast"
	"go/constant"
	"go/types"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/all"
	_ "github.com/rclone/rclone/cmd/all"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// dynamicConfigKeys lists the config keys which are computed at
// runtime so can't be checked statically, by package and expression,
// with the keys the expression can produce.
//
// These are still checked at runtime by the config file setter.
var dynamicConfigKeys = map[string]map[string][]string{
	"github.com/rclone/rclone/backend/sftp": {
		`fmt.Sprintf("%vsum_command", hashType)`: {"md5sum_command", "sha1sum_command", "crc32sum_command", "sha256sum_command", "blake3sum_command", "xxh3sum_command", "xxh128sum_command"},
	},
}

// isConfigWizard returns true if the function named fn only runs
// while the remote is being configured, so the config keys it saves
// don't need to be marked Written.
//
// The Config callbacks are written as closures in init.
func isConfigWizard(fn string) bool {
	return fn == "Config" || fn == "init"
}

// backendPackage returns the import path of the package which
// registered ri.
func backendPackage(ri *fs.RegInfo) string {
	name := runtime.FuncForPC(reflect.ValueOf(ri.NewFs).Pointer()).Name()
	// name is like "github.com/rclone/rclone/backend/drive.NewFs" or
	// "github.com/rclone/rclone/backend/drive.init.func1"
	slash := strings.LastIndex(name, "/")
	if dot := strings.Index(name[slash:], "."); dot >= 0 {
		name = name[:slash+dot]
	}
	return name
}

// isConfigmapSetter returns true if t is a configmap type which
// saves config (but not configmap.Simple which is just a map).
func isConfigmapSetter(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return false
	}
	return n.Obj().Pkg().Path() == "github.com/rclone/rclone/fs/config/configmap" && n.Obj().Name() != "Simple"
}

// configKeyArg returns the argument holding the config key if call
// saves config, or nil if it doesn't.
//
// isToken is set if the call saves the OAuth token, either directly
// or from the token source of the client it makes when the token is
// refreshed.
func configKeyArg(info *types.Info, call *ast.CallExpr) (keyArg ast.Expr, isToken bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, false
	}
	switch sel.Sel.Name {
	case "Set":
		if tv, ok := info.Types[sel.X]; ok && len(call.Args) == 2 && isConfigmapSetter(tv.Type) {
			return call.Args[0], false
		}
	case "PutToken", "NewClient", "NewClientWithBaseClient", "NewClientCredentialsClient":
		if obj := info.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "github.com/rclone/rclone/lib/oauthutil" {
			return nil, true
		}
	case "ConfigFileSet", "FileSetValue", "SetValueAndSave":
		if len(call.Args) == 3 {
			return call.Args[1], false
		}
	}
	return nil, false
}

// TestConfigKeysHaveOptions checks that every config key a backend
// saves is one of its config options, and that the options for the
// keys it saves while running are marked Written.
//
// Keys with no option aren't redacted by "rclone config redacted" and
// can't be set with flags or environment variables.
func TestConfigKeysHaveOptions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode as it type checks all the backends")
	}

	// Find the options for each backend package
	options := map[string]map[string]*fs.Option{}
	for _, ri := range fs.Registry {
		pkg := backendPackage(ri)
		if options[pkg] == nil {
			options[pkg] = map[string]*fs.Option{}
		}
		for i := range ri.Options {
			options[pkg][ri.Options[i].Name] = &ri.Options[i]
		}
	}

	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:  "../..",
	}
	pkgs, err := packages.Load(cfg, "./backend/...")
	require.NoError(t, err)
	require.NotEmpty(t, pkgs)

	checked := 0
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			t.Errorf("%s: %v", pkg.PkgPath, e)
		}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				checked += checkConfigKeys(t, pkg, decl, options[pkg.PkgPath])
			}
		}
	}
	// Make sure the search is finding things
	assert.Greater(t, checked, 50)
}

// checkConfigKeys checks the config keys saved in decl have options
// and that those saved while running are marked Written, returning
// the number of keys checked.
func checkConfigKeys(t *testing.T, pkg *packages.Package, decl ast.Decl, options map[string]*fs.Option) (checked int) {
	fn := "" // name of the enclosing top level function
	if fd, ok := decl.(*ast.FuncDecl); ok {
		fn = fd.Name.Name
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		keyArg, isToken := configKeyArg(pkg.TypesInfo, call)
		var keys []string
		switch {
		case isToken:
			keys = []string{"token"}
		case keyArg == nil:
			return true
		default:
			tv := pkg.TypesInfo.Types[keyArg]
			if tv.Value == nil || tv.Value.Kind() != constant.String {
				expr := types.ExprString(keyArg)
				keys = dynamicConfigKeys[pkg.PkgPath][expr]
				assert.NotEmpty(t, keys, "%v: config key %s isn't a constant - add it to dynamicConfigKeys if this is intended", pkg.Fset.Position(call.Pos()), expr)
			} else {
				keys = []string{constant.StringVal(tv.Value)}
			}
		}
		for _, key := range keys {
			checked++
			opt := options[key]
			if !assert.NotNil(t, opt, "%v: config key %q has no config option in %s", pkg.Fset.Position(call.Pos()), key, pkg.PkgPath) {
				continue
			}
			if !isConfigWizard(fn) {
				assert.True(t, opt.Written, "%v: config key %q is saved by %s while running so its option must be marked Written", pkg.Fset.Position(call.Pos()), key, fn)
			}
		}
		return true
	})
	return checked
}

// notSecretOptions lists the options, as "backend.option" or
// "global block.option", whose names look like a secret but which
// aren't one.
var notSecretOptions = map[string]bool{
	"ftp.passive_port": true, // range of ports
	"sftp.pubkey":      true, // public key
	"swift.auth":       true, // URL of the auth server
}

// notSecretSuffix matches option names which look like a secret but
// name a URL, a file, a command or other non-secret.
var notSecretSuffix = regexp.MustCompile(`(?:_url|URL|_file|_expiry|_version|_command|_htpasswd)$`)

// TestSecretOptionsAreSensitive checks that options whose names look
// like they hold a secret are marked IsPassword or Sensitive, so they
// are redacted from logs and rclone config redacted.
func TestSecretOptionsAreSensitive(t *testing.T) {
	secretName := regexp.MustCompile(`key|token|secret|pass|auth`)
	used := map[string]bool{}
	check := func(block string, options fs.Options) {
		for _, opt := range options {
			switch opt.Default.(type) {
			case string, []string:
			default:
				continue // only a string or list can hold a secret
			}
			// A path or a program isn't the secret itself
			if opt.IsPassword || opt.Sensitive || opt.IsPath || opt.Exec || !secretName.MatchString(opt.Name) || notSecretSuffix.MatchString(opt.Name) {
				continue
			}
			name := block + "." + opt.Name
			if notSecretOptions[name] {
				used[name] = true
				continue
			}
			assert.Fail(t, "option looks like a secret but isn't marked IsPassword or Sensitive", "%s - mark it Sensitive or add it to notSecretOptions", name)
		}
	}
	for _, ri := range fs.Registry {
		check(ri.Name, ri.Options)
	}
	for _, oi := range fs.OptionsRegistry {
		check(oi.Name, oi.Options)
	}
	for name := range notSecretOptions {
		assert.True(t, used[name], "%s in notSecretOptions isn't needed - remove it", name)
	}
}

// notPathOptions lists the options, as "backend.option" or
// "global block.option", whose names look like a local path but which
// aren't one.
var notPathOptions = map[string]bool{
	"main.backup_dir": true, // remote path
	"sftp.pubkey":     true, // public key
}

// pathName matches option names which look like a local path.
var pathName = regexp.MustCompile(`(?:_file|_path|_dir|cert|_ca|key|_from|htpasswd|template|socket|ccache)$`)

// TestPathOptionsAreIsPath checks that options whose names look like a
// local path are marked IsPath, so a program using rclone can tell
// which options read or write files on this machine.
func TestPathOptionsAreIsPath(t *testing.T) {
	used := map[string]bool{}
	check := func(block string, options fs.Options) {
		for _, opt := range options {
			switch opt.Default.(type) {
			case string, []string:
			default:
				continue // only a string or list can hold a path
			}
			// A secret isn't a path
			if opt.IsPath || opt.Exec || opt.IsPassword || opt.Sensitive || !pathName.MatchString(opt.Name) {
				continue
			}
			name := block + "." + opt.Name
			if notPathOptions[name] {
				used[name] = true
				continue
			}
			assert.Fail(t, "option looks like a local path but isn't marked IsPath", "%s - mark it IsPath or add it to notPathOptions", name)
		}
	}
	for _, ri := range fs.Registry {
		check(ri.Name, ri.Options)
	}
	for _, oi := range fs.OptionsRegistry {
		check(oi.Name, oi.Options)
	}
	for name := range notPathOptions {
		assert.True(t, used[name], "%s in notPathOptions isn't needed - remove it", name)
	}
}
