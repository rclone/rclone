package fs

import (
	"context"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setExecPolicy sets --exec-disable and --exec-allow for the
// duration of the test
func setExecPolicy(t *testing.T, disable bool, allow ...string) {
	ci := GetConfig(context.Background())
	oldDisable, oldAllow := ci.ExecDisable, ci.ExecAllow
	ci.ExecDisable, ci.ExecAllow = disable, allow
	t.Cleanup(func() { ci.ExecDisable, ci.ExecAllow = oldDisable, oldAllow })
}

// makeProgram makes an empty file called name in dir to stand in for
// a program and returns its path
func makeProgram(t *testing.T, dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	require.NoError(t, os.MkdirAll(dir, 0o777))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, nil, 0o755))
	return path
}

func TestCheckExec(t *testing.T) {
	// The real path, as macOS has /var as a symlink to /private/var
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bin := filepath.Join(dir, "bin")
	prog := makeProgram(t, bin, "prog")
	other := makeProgram(t, bin, "other")
	sub := makeProgram(t, filepath.Join(bin, "sub"), "prog")
	outside := makeProgram(t, filepath.Join(dir, "outside"), "prog")
	sep := string(filepath.Separator)

	check := func(path string) error {
		return CheckExec(exec.Command(path, "arg"))
	}

	t.Run("NoPolicy", func(t *testing.T) {
		setExecPolicy(t, false)
		assert.NoError(t, check(outside))
	})

	t.Run("Disable", func(t *testing.T) {
		setExecPolicy(t, true)
		assert.ErrorContains(t, check(prog), "--exec-disable")
	})

	t.Run("DisableWinsOverAllow", func(t *testing.T) {
		setExecPolicy(t, true, prog)
		assert.ErrorContains(t, check(prog), "--exec-disable")
	})

	t.Run("File", func(t *testing.T) {
		setExecPolicy(t, false, prog)
		assert.NoError(t, check(prog))
		assert.ErrorContains(t, check(other), "--exec-allow")
	})

	t.Run("DirShorthand", func(t *testing.T) {
		setExecPolicy(t, false, bin+sep)
		assert.NoError(t, check(prog))
		assert.NoError(t, check(other))
		assert.Error(t, check(sub))
		assert.Error(t, check(outside))
	})

	t.Run("DirStar", func(t *testing.T) {
		setExecPolicy(t, false, filepath.Join(bin, "*"))
		assert.NoError(t, check(prog))
		assert.Error(t, check(sub))
	})

	t.Run("DirStarStar", func(t *testing.T) {
		setExecPolicy(t, false, filepath.Join(bin, "**"))
		assert.NoError(t, check(prog))
		assert.NoError(t, check(sub))
		assert.Error(t, check(outside))
	})

	t.Run("Braces", func(t *testing.T) {
		setExecPolicy(t, false, filepath.Join(bin, "{prog,nothing}*"))
		assert.NoError(t, check(prog))
		assert.Error(t, check(other))
	})

	t.Run("Relative", func(t *testing.T) {
		setExecPolicy(t, false, filepath.Join("bin", "prog"))
		assert.ErrorContains(t, check(prog), "absolute")
	})

	t.Run("BareName", func(t *testing.T) {
		t.Setenv("PATH", bin)
		setExecPolicy(t, false, "prog")
		assert.NoError(t, check("prog"))
		assert.NoError(t, check(prog))
		assert.Error(t, check(outside))
	})

	t.Run("NotFound", func(t *testing.T) {
		setExecPolicy(t, false, bin+sep)
		assert.Error(t, check(filepath.Join(bin, "missing")))
	})

	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}

	t.Run("SymlinkToAllowed", func(t *testing.T) {
		link := filepath.Join(dir, "link-to-prog")
		require.NoError(t, os.Symlink(prog, link))
		setExecPolicy(t, false, bin+sep)
		assert.NoError(t, check(link))
	})

	t.Run("SymlinkOutOfAllowed", func(t *testing.T) {
		link := filepath.Join(bin, "link-to-outside")
		require.NoError(t, os.Symlink(outside, link))
		setExecPolicy(t, false, bin+sep)
		assert.ErrorContains(t, check(link), "--exec-allow")
	})

	t.Run("GlobCharsInDir", func(t *testing.T) {
		odd := filepath.Join(dir, "odd {dir} [1]")
		oddProg := makeProgram(t, odd, "prog")
		near := makeProgram(t, filepath.Join(dir, "odd dir 1"), "prog")
		// Glob characters in an entry are escaped with \
		setExecPolicy(t, false, filepath.Join(dir, `odd \{dir\} \[1\]`, "*"))
		assert.NoError(t, check(oddProg))
		assert.Error(t, check(near))
		// They needn't be when they come from resolving a symlink
		link := filepath.Join(dir, "odd-link")
		require.NoError(t, os.Symlink(odd, link))
		setExecPolicy(t, false, filepath.Join(link, "*"))
		assert.NoError(t, check(oddProg))
		assert.Error(t, check(near))
	})

	t.Run("SymlinkInPattern", func(t *testing.T) {
		linkDir := filepath.Join(dir, "current")
		require.NoError(t, os.Symlink(bin, linkDir))
		setExecPolicy(t, false, filepath.Join(linkDir, "*"))
		assert.NoError(t, check(prog))
		assert.NoError(t, check(filepath.Join(linkDir, "prog")))
	})
}

// Check validates --exec-allow so a bad entry is an error at start-up
func TestConfigInfoCheckExecAllow(t *testing.T) {
	_, ci := AddConfig(context.Background())
	ci.ExecAllow = []string{"relative/prog"}
	assert.ErrorContains(t, ci.Check(), "absolute")
	ci.ExecAllow = []string{"/{unclosed"}
	assert.Error(t, ci.Check())
	ci.ExecAllow = []string{"name-not-on-the-path-for-rclone-test"}
	assert.Error(t, ci.Check())
}

// Every program rclone starts must be checked with CheckExec, apart
// from those which only the command line can start.
func TestExecIsChecked(t *testing.T) {
	notChecked := map[string]string{
		"cmd/cmd.go":                   "lsof for debugging, from the command line",
		"cmd/gitannex/extension.go":    "git, to read git-annex's settings, from the command line",
		"cmd/nfsmount/nfsmount.go":     "mount, umount and sudo, which nfsmount needs to work",
		"cmd/selfupdate/selfupdate.go": "the package manager, from the command line",
		"lib/daemonize/daemon_unix.go": "rclone itself, from the command line",
	}
	skipDirs := map[string]bool{
		"bin":       true, // build tools
		"fstest":    true, // test framework
		"vfstest":   true,
		"servetest": true,
		"docs":      true,
		"testdata":  true,
	}
	startsProgram := regexp.MustCompile(`\bexec\.Command(Context)?\(|\bos\.StartProcess\(`)
	root := ".."
	err := filepath.WalkDir(root, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || skipDirs[d.Name()]) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		starts := len(startsProgram.FindAllIndex(data, -1))
		if starts == 0 || notChecked[rel] != "" {
			return nil
		}
		checks := strings.Count(string(data), "CheckExec(")
		assert.GreaterOrEqual(t, checks, starts, "%s starts %d programs but calls CheckExec %d times", rel, starts, checks)
		return nil
	})
	require.NoError(t, err)
}
