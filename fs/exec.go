package fs

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/rclone/rclone/lib/glob"
)

// CheckExec returns an error if --exec-disable or --exec-allow forbid
// running the program cmd would run.
//
// Call it before starting a program which an option chooses, or which
// an rc call can start. Programs a command runs as part of its own
// work, such as mount for nfsmount, aren't checked. The program is
// matched by its absolute path with symlinks resolved. The arguments
// aren't checked.
//
// The policy is read from the global config, as it can't be changed
// per call.
func CheckExec(cmd *exec.Cmd) error {
	ci := GetConfig(context.Background())
	if !ci.ExecDisable && len(ci.ExecAllow) == 0 {
		return nil
	}
	name := cmd.Path
	if len(cmd.Args) > 0 {
		name = cmd.Args[0]
	}
	if ci.ExecDisable {
		return fmt.Errorf("not running %q: running programs is disabled by --exec-disable", name)
	}
	allow, err := compileExecAllow(ci.ExecAllow)
	if err != nil {
		return err
	}
	if cmd.Err != nil {
		return fmt.Errorf("not running %q: %w", name, cmd.Err)
	}
	path := cmd.Path
	if !filepath.IsAbs(path) && cmd.Dir != "" {
		path = filepath.Join(cmd.Dir, path)
	}
	path, err = filepath.Abs(path)
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return fmt.Errorf("not running %q: %w", name, err)
	}
	matchPath := execMatchPath(path)
	for _, re := range allow {
		if re.MatchString(matchPath) {
			return nil
		}
	}
	return fmt.Errorf("not running %q: %q doesn't match --exec-allow", name, path)
}

// errExecStartup is the advice for setting an option which runs a
// program.
var errExecStartup = errors.New("set it on the command line, in the environment or in the config file")

// checkExecPerCall returns an error unless rclone was started with
// --exec-allow and it allows program, which an rc call is setting.
//
// The program is checked again with CheckExec when it is run.
func checkExecPerCall(program string) error {
	ci := GetConfig(context.Background())
	if len(ci.ExecAllow) == 0 || ci.ExecDisable {
		return fmt.Errorf("%w, or allow the program with --exec-allow", errExecStartup)
	}
	if program == "" {
		return nil
	}
	return CheckExec(exec.Command(program))
}

// checkExecValuePerCall is checkExecPerCall for the value of an option
// which is a command line.
func checkExecValuePerCall(value string) error {
	var args SpaceSepList
	if err := args.Set(value); err != nil {
		return err
	}
	program := ""
	if len(args) > 0 {
		program = args[0]
	}
	return checkExecPerCall(program)
}

// The last compiled --exec-allow, as compiling it reads the disk
var (
	execAllowMu       sync.Mutex
	execAllowKey      string
	execAllowCompiled []*regexp.Regexp
	execAllowErr      error
	execAllowValid    bool
)

// compileExecAllow returns the regexps for the --exec-allow entries
// in allow, compiling them only if they have changed.
func compileExecAllow(allow []string) ([]*regexp.Regexp, error) {
	key := strings.Join(allow, "\x00")
	execAllowMu.Lock()
	defer execAllowMu.Unlock()
	if !execAllowValid || key != execAllowKey {
		execAllowCompiled, execAllowErr = compileExecAllowEntries(allow)
		execAllowKey = key
		execAllowValid = true
	}
	return execAllowCompiled, execAllowErr
}

// execMatchPath returns path in the form the --exec-allow regexps match.
//
// The glob regexps match paths with / separators and the leading /
// removed, so C:\bin\prog is C:/bin/prog and /bin/prog is bin/prog.
func execMatchPath(path string) string {
	return strings.TrimPrefix(filepath.ToSlash(path), "/")
}

// escapeGlob escapes the glob special characters in s
func escapeGlob(s string) string {
	var out strings.Builder
	for _, c := range s {
		if strings.ContainsRune(`*?[]{}\`, c) {
			out.WriteByte('\\')
		}
		out.WriteRune(c)
	}
	return out.String()
}

// compileExecAllowEntries compiles the --exec-allow entries into regexps
// which match the output of execMatchPath.
func compileExecAllowEntries(allow []string) (out []*regexp.Regexp, err error) {
	ignoreCase := runtime.GOOS == "windows"
	for _, entry := range allow {
		var re *regexp.Regexp
		var checkWritable []string
		switch {
		case entry == "":
			return nil, errors.New("--exec-allow: empty entry")
		case !strings.ContainsAny(entry, `/\*?[{`):
			// A bare program name is looked up on the PATH once, now
			path, err := exec.LookPath(entry)
			if err == nil {
				path, err = filepath.Abs(path)
			}
			if err == nil {
				path, err = filepath.EvalSymlinks(path)
			}
			if err != nil {
				return nil, fmt.Errorf("--exec-allow %q: %w", entry, err)
			}
			prefix := ""
			if ignoreCase {
				prefix = "(?i)"
			}
			re = regexp.MustCompile(prefix + "^" + regexp.QuoteMeta(execMatchPath(path)) + "$")
			checkWritable = []string{path, filepath.Dir(path)}
		default:
			pattern := entry
			if strings.HasSuffix(pattern, "/") || strings.HasSuffix(pattern, string(filepath.Separator)) {
				pattern += "*"
			}
			if !filepath.IsAbs(pattern) {
				return nil, fmt.Errorf("--exec-allow %q: must be an absolute path or a program name", entry)
			}
			// Resolve symlinks in the part before the first glob
			// character, so it matches the resolved program path.
			fixed, rest := pattern, ""
			if i := strings.IndexAny(pattern, "*?[{"); i >= 0 {
				j := strings.LastIndexAny(pattern[:i], `/`+string(filepath.Separator))
				fixed, rest = pattern[:j+1], pattern[j+1:]
			}
			if real, err := filepath.EvalSymlinks(fixed); err == nil {
				if rest != "" {
					real += string(filepath.Separator)
				}
				fixed = real
			}
			if rest == "" {
				checkWritable = []string{fixed, filepath.Dir(fixed)}
			} else {
				checkWritable = []string{fixed}
			}
			re, err = glob.PathToRegexp("/"+escapeGlob(execMatchPath(fixed))+execMatchPath(rest), ignoreCase)
			if err != nil {
				return nil, fmt.Errorf("--exec-allow %q: %w", entry, err)
			}
		}
		for _, path := range checkWritable {
			if execWritable(path) {
				Logf(nil, "--exec-allow %q: this user can write to %q, so anything which can write there can choose the programs rclone runs", entry, path)
			}
		}
		out = append(out, re)
	}
	return out, nil
}
