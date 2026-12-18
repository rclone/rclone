package gitannex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/testy"
	"github.com/rclone/rclone/lib/buildinfo"
	"github.com/rclone/rclone/lib/israce"
)

// checkRcloneBinaryVersion runs whichever rclone is on the PATH and checks
// whether it reports a version that matches the test's expectations. Returns
// nil when the version is the expected version, otherwise returns an error.
func checkRcloneBinaryVersion(t *testing.T) error {
	// versionInfo is a subset of information produced by "core/version".
	type versionInfo struct {
		Version string
		IsGit   bool
		GoTags  string
	}

	cmd := exec.Command("rclone", "rc", "--loopback", "core/version")
	stdout, err := cmd.Output()
	require.NoError(t, err)

	var parsed versionInfo
	if err := json.Unmarshal(stdout, &parsed); err != nil {
		return fmt.Errorf("failed to parse rclone version: %w", err)
	}
	if parsed.Version != fs.Version {
		return fmt.Errorf("expected version %q, but got %q", fs.Version, parsed.Version)
	}
	if parsed.IsGit != strings.HasSuffix(fs.Version, "-DEV") {
		return errors.New("expected rclone to be a dev build")
	}
	_, tagString := buildinfo.GetLinkingAndTags()
	if parsed.GoTags != tagString {
		// TODO: Skip the test when tags do not match.
		t.Logf("expected tag string %q, but got %q. Not skipping!", tagString, parsed.GoTags)
	}
	return nil
}

// countFilesRecursively returns the number of files nested underneath `dir`. It
// counts files only and excludes directories.
func countFilesRecursively(t *testing.T, dir string) int {
	remoteFiles, err := os.ReadDir(dir)
	require.NoError(t, err)

	var count int
	for _, f := range remoteFiles {
		if f.IsDir() {
			subdir := filepath.Join(dir, f.Name())
			count += countFilesRecursively(t, subdir)
		} else {
			count++
		}
	}
	return count
}

func findFileWithContents(t *testing.T, dir string, wantContents []byte) bool {
	remoteFiles, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, f := range remoteFiles {
		fPath := filepath.Join(dir, f.Name())
		if f.IsDir() {
			if findFileWithContents(t, fPath, wantContents) {
				return true
			}
		} else {
			contents, err := os.ReadFile(fPath)
			require.NoError(t, err)
			if bytes.Equal(contents, wantContents) {
				return true
			}
		}
	}
	return false
}

type e2eTestingContext struct {
	t                *testing.T
	tempDir          string
	binDir           string
	homeDir          string
	configDir        string
	rcloneConfigDir  string
	ephemeralRepoDir string
}

// makeE2eTestingContext sets up a new e2eTestingContext rooted under
// `t.TempDir()`. It creates the skeleton directory structure shown below in the
// temp directory without creating any files.
//
//	.
//	|-- bin
//	|   `-- git-annex-remote-rclone-builtin -> ${PATH_TO_RCLONE_BINARY}
//	|-- ephemeralRepo
//	`-- user
//		`-- .config
//			`-- rclone
//				`-- rclone.conf
func makeE2eTestingContext(t *testing.T) e2eTestingContext {
	tempDir := t.TempDir()

	binDir := filepath.Join(tempDir, "bin")
	homeDir := filepath.Join(tempDir, "user")
	configDir := filepath.Join(homeDir, ".config")
	rcloneConfigDir := filepath.Join(configDir, "rclone")
	ephemeralRepoDir := filepath.Join(tempDir, "ephemeralRepo")

	for _, dir := range []string{binDir, homeDir, configDir, rcloneConfigDir, ephemeralRepoDir} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}

	return e2eTestingContext{t, tempDir, binDir, homeDir, configDir, rcloneConfigDir, ephemeralRepoDir}
}

// Install the symlink that enables git-annex to invoke "rclone gitannex"
// without explicitly specifying the subcommand.
func (e *e2eTestingContext) installRcloneGitannexSymlink(t *testing.T) {
	rcloneBinaryPath, err := exec.LookPath("rclone")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(
		rcloneBinaryPath,
		filepath.Join(e.binDir, "git-annex-remote-rclone-builtin")))
}

// Install a rclone.conf file in an appropriate location in the fake home
// directory. The config defines an rclone remote named "MyRcloneRemote" using
// the local backend.
func (e *e2eTestingContext) installRcloneConfig(t *testing.T) {
	// Install the rclone.conf file that defines the remote.
	rcloneConfigPath := filepath.Join(e.rcloneConfigDir, "rclone.conf")
	rcloneConfigContents := "[MyRcloneRemote]\ntype = local"
	require.NoError(t, os.WriteFile(rcloneConfigPath, []byte(rcloneConfigContents), 0600))
}

// runInRepo runs the given command from within the ephemeral repo directory. To
// prevent accidental changes in the real home directory, it sets the HOME
// variable to a subdirectory of the temp directory. It also ensures that the
// git-annex-remote-rclone-builtin symlink will be found by extending the PATH.
func (e *e2eTestingContext) runInRepo(t *testing.T, command string, args ...string) string {
	t.Helper()
	if testing.Verbose() {
		t.Logf("Running %s %v\n", command, args)
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = e.ephemeralRepoDir
	cmd.Env = []string{
		"HOME=" + e.homeDir,
		"PATH=" + os.Getenv("PATH") + ":" + e.binDir,
	}
	buf, err := cmd.CombinedOutput()
	require.NoError(t, err, fmt.Sprintf("+ %s %v failed:\n%s\n", command, args, buf))
	return string(buf)
}

func TestAsyncProtocolLogPrefix(t *testing.T) {
	const prefix = "[2026-11-26 16:58:31.458191008] (Annex.ExternalAddonProcess) /tmp/helper[1] "
	output := prefix + "<-- EXTENSIONS INFO ASYNC\n" +
		prefix + "--> EXTENSIONS ASYNC\n" +
		prefix + "--> J 1 PREPARE-SUCCESS\n" +
		prefix + "--> J 1 TRANSFER-SUCCESS STORE key1\n" +
		"copy file2 (from MyTestRemote...) " + prefix + "--> J 2 TRANSFER-SUCCESS STORE key2\n"
	checkAsyncTransfers(t, output, "STORE", 2)
}

// Progress output can precede the debug prefix in CombinedOutput.
const annexDebugPrefix = `(?m)\[[0-9]{4}-[0-9]{2}-[0-9]{2} [^\r\n\]]+\] \([^\r\n)]+\) `

// checkAsyncProtocol checks negotiation and tagged replies when git-annex offers ASYNC.
func checkAsyncProtocol(t *testing.T, output string) bool {
	t.Helper()
	messages := regexp.MustCompile(annexDebugPrefix+`([^\r\n]+?) (<--|-->) ([^\r\n]+)`).FindAllStringSubmatch(output, -1)
	require.NotEmpty(t, messages, "git-annex --debug must report the helper protocol")
	offered := map[string]bool{}
	accepted := map[string]bool{}
	taggedReplies := map[string]bool{}
	for _, message := range messages {
		process, direction, body := message[1], message[2], message[3]
		fields := strings.Fields(body)
		if fields[0] == "EXTENSIONS" && slices.Contains(fields[1:], "ASYNC") {
			if direction == "<--" {
				offered[process] = true
			} else {
				accepted[process] = true
			}
			t.Logf("%s %s %s", process, direction, body)
		}
		if direction == "-->" && fields[0] == "J" {
			require.GreaterOrEqual(t, len(fields), 3)
			if strings.HasSuffix(fields[2], "-SUCCESS") && !taggedReplies[process] {
				taggedReplies[process] = true
				t.Logf("%s %s %s", process, direction, body)
			}
		}
	}
	for process := range offered {
		require.True(t, accepted[process], "%s must accept the advertised ASYNC extension", process)
		require.True(t, taggedReplies[process], "%s must reply with job tags after negotiating ASYNC", process)
	}
	if len(offered) == 0 {
		t.Log("git-annex did not advertise ASYNC; exercised the serial protocol")
	}
	return len(offered) != 0
}

// checkAsyncTransfers checks that multiple transfer jobs share one helper process.
func checkAsyncTransfers(t *testing.T, output, operation string, wantFiles int) {
	t.Helper()
	if !checkAsyncProtocol(t, output) {
		return
	}
	pattern := annexDebugPrefix + `([^\r\n]+?) --> J (\S+) TRANSFER-SUCCESS ` + operation + ` (\S+)`
	transfers := regexp.MustCompile(pattern).FindAllStringSubmatch(output, -1)
	processes, jobs, keys := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, transfer := range transfers {
		processes[transfer[1]] = true
		jobs[transfer[2]] = true
		keys[transfer[3]] = true
		t.Logf("%s --> J %s TRANSFER-SUCCESS %s %s", transfer[1], transfer[2], operation, transfer[3])
	}
	require.Len(t, processes, 1, "parallel transfers must share one ASYNC helper")
	require.GreaterOrEqual(t, len(jobs), 2, "parallel transfers must use multiple job IDs")
	require.Len(t, keys, wantFiles, "all files must complete with tagged transfer responses")
}

// createGitRepo creates an empty git-annex repository in the ephemeral repo
// directory. The "global" git config it writes is ultimately scoped to the
// calling test thanks to runInRepo() overriding the HOME environment variable.
func (e *e2eTestingContext) createGitRepo(t *testing.T) {
	gitConfig := "[user]\n" +
		"\tname = User Name\n" +
		"\temail = user@example.com\n" +
		"[init]\n" +
		"\tdefaultBranch = main\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(e.homeDir, ".gitconfig"), []byte(gitConfig), 0600))
	e.runInRepo(t, "git", "init")
	e.runInRepo(t, "git", "annex", "init")
}

func skipE2eTestIfNecessary(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping due to short mode.")
	}

	// TODO(#7984): Port e2e tests to `fstest` framework.
	if *fstest.RemoteName != "" {
		t.Skip("Skipping because fstest remote was specified.")
	}

	if runtime.GOOS == "darwin" && testy.CI() {
		t.Skip("Skipping on macOS CI - tests frequently time out")
	}

	// The code under test runs in a separate rclone subprocess which is not
	// built with race instrumentation, so running these tests under the race
	// detector costs time without adding any race coverage.
	if israce.Enabled {
		t.Skip("Skipping because the race detector cannot observe the rclone subprocess")
	}

	// TODO: Support e2e tests on Windows. Need to evaluate the semantics of the
	// HOME and PATH environment variables.
	switch runtime.GOOS {
	case "darwin",
		"freebsd",
		"linux",
		"netbsd",
		"openbsd",
		"plan9",
		"solaris":
	default:
		t.Skipf("GOOS %q is not supported.", runtime.GOOS)
	}

	if err := checkRcloneBinaryVersion(t); err != nil {
		t.Skipf("Skipping due to rclone version: %s", err)
	}

	if _, err := exec.LookPath("git-annex"); err != nil {
		t.Skipf("Skipping because git-annex was not found: %s", err)
	}
}

// This end-to-end test runs `git annex testremote` in a temporary git repo.
// This test will be skipped unless the `rclone` binary on PATH reports the
// expected version.
//
// When run on CI, an rclone binary built from HEAD will be on the PATH. When
// running locally, you will likely need to ensure the current binary is on the
// PATH like so:
//
//	go build && PATH="$(realpath .):$PATH" go test -v ./cmd/gitannex/...
//
// In the future, this test will probably be extended to test a number of
// parameters like repo layouts, and runtime may suffer from a combinatorial
// explosion.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	skipE2eTestIfNecessary(t)

	for _, mode := range allLayoutModes() {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			testingContext := makeE2eTestingContext(t)
			testingContext.installRcloneGitannexSymlink(t)
			testingContext.installRcloneConfig(t)
			testingContext.createGitRepo(t)

			testingContext.runInRepo(t, "git", "annex", "initremote", "MyTestRemote",
				"type=external", "externaltype=rclone-builtin", "encryption=none",
				"rcloneremotename=MyRcloneRemote", "rcloneprefix="+testingContext.ephemeralRepoDir,
				"rclonelayout="+string(mode))

			// Layout modes only vary how object paths are constructed, so
			// one layout mode gets the full testremote suite for depth. The
			// rest use --fast, which still exercises every special remote
			// protocol operation but skips the key size and chunking matrix
			// that mostly tests git-annex itself.
			if mode == layoutModeNodir {
				output := testingContext.runInRepo(t, "git", "annex", "testremote", "--debug", "MyTestRemote")
				checkAsyncProtocol(t, output)
			} else {
				output := testingContext.runInRepo(t, "git", "annex", "testremote", "--debug", "--fast", "MyTestRemote")
				checkAsyncProtocol(t, output)
			}
		})
	}
}

// For each layout mode, migrate a single remote from git-annex-remote-rclone
// to git-annex-remote-rclone-builtin and verify that annexed files remain
// accessible.
func TestEndToEndMigration(t *testing.T) {
	t.Parallel()
	skipE2eTestIfNecessary(t)

	if _, err := exec.LookPath("git-annex-remote-rclone"); err != nil {
		t.Skipf("Skipping because git-annex-remote-rclone was not found: %s", err)
	}

	for _, mode := range allLayoutModes() {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			tc := makeE2eTestingContext(t)
			tc.installRcloneGitannexSymlink(t)
			tc.installRcloneConfig(t)
			tc.createGitRepo(t)

			remoteStorage := filepath.Join(tc.tempDir, "remotePrefix")
			require.NoError(t, os.Mkdir(remoteStorage, 0777))

			tc.runInRepo(t,
				"git", "annex", "initremote", "MigratedRemote",
				"type=external", "externaltype=rclone", "encryption=none",
				"target=MyRcloneRemote",
				"rclone_layout="+string(mode),
				"prefix="+remoteStorage,
			)

			fooFileContents := []byte{1, 2, 3, 4}
			fooFilePath := filepath.Join(tc.ephemeralRepoDir, "foo")
			require.NoError(t, os.WriteFile(fooFilePath, fooFileContents, 0700))
			tc.runInRepo(t, "git", "annex", "add", "foo")
			tc.runInRepo(t, "git", "commit", "-m", "Add foo file")
			// Git-annex objects are not writable, which prevents `testing` from
			// cleaning up the temp directory. We can work around this by
			// explicitly dropping any files we add to the annex.
			t.Cleanup(func() { tc.runInRepo(t, "git", "annex", "drop", "--force", "foo") })

			tc.runInRepo(t, "git", "annex", "copy", "--to=MigratedRemote", "foo")
			tc.runInRepo(t, "git", "annex", "fsck", "--from=MigratedRemote", "foo")

			tc.runInRepo(t,
				"git", "annex", "enableremote", "MigratedRemote",
				"externaltype=rclone-builtin",
				"rcloneremotename=MyRcloneRemote",
				"rclonelayout="+string(mode),
				"rcloneprefix="+remoteStorage,
			)

			output := tc.runInRepo(t, "git", "annex", "fsck", "--debug", "--from=MigratedRemote", "foo")
			checkAsyncProtocol(t, output)
		})
	}
}

// For each layout mode, create two git-annex remotes with externaltype=rclone
// and externaltype=rclone-builtin respectively. Test that files copied to one
// remote are present on the other. Similarly, test that files deleted from one
// are removed on the other.
func TestEndToEndRepoLayoutCompat(t *testing.T) {
	t.Parallel()
	skipE2eTestIfNecessary(t)

	if _, err := exec.LookPath("git-annex-remote-rclone"); err != nil {
		t.Skipf("Skipping because git-annex-remote-rclone was not found: %s", err)
	}

	for _, mode := range allLayoutModes() {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			tc := makeE2eTestingContext(t)
			tc.installRcloneGitannexSymlink(t)
			tc.installRcloneConfig(t)
			tc.createGitRepo(t)

			remoteStorage := filepath.Join(tc.tempDir, "remotePrefix")
			require.NoError(t, os.Mkdir(remoteStorage, 0777))

			tc.runInRepo(t,
				"git", "annex", "initremote", "Control",
				"type=external", "externaltype=rclone", "encryption=none",
				"target=MyRcloneRemote",
				"rclone_layout="+string(mode),
				"prefix="+remoteStorage)

			tc.runInRepo(t,
				"git", "annex", "initremote", "Experiment",
				"type=external", "externaltype=rclone-builtin", "encryption=none",
				"rcloneremotename=MyRcloneRemote",
				"rclonelayout="+string(mode),
				"rcloneprefix="+remoteStorage)

			fooFileContents := []byte{1, 2, 3, 4}
			fooFilePath := filepath.Join(tc.ephemeralRepoDir, "foo")
			require.NoError(t, os.WriteFile(fooFilePath, fooFileContents, 0700))
			tc.runInRepo(t, "git", "annex", "add", "foo")
			tc.runInRepo(t, "git", "commit", "-m", "Add foo file")
			// Git-annex objects are not writable, which prevents `testing` from
			// cleaning up the temp directory. We can work around this by
			// explicitly dropping any files we add to the annex.
			t.Cleanup(func() { tc.runInRepo(t, "git", "annex", "drop", "--force", "foo") })

			require.Equal(t, 0, countFilesRecursively(t, remoteStorage))
			require.False(t, findFileWithContents(t, remoteStorage, fooFileContents))

			// Copy the file to Control and verify it's present on Experiment.

			tc.runInRepo(t, "git", "annex", "copy", "--to=Control", "foo")
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			output := tc.runInRepo(t, "git", "annex", "fsck", "--debug", "--from=Experiment", "foo")
			checkAsyncProtocol(t, output)
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			// Drop the file locally and verify we can copy it back from Experiment.

			tc.runInRepo(t, "git", "annex", "drop", "--force", "foo")
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			tc.runInRepo(t, "git", "annex", "copy", "--from=Experiment", "foo")
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			// Drop the file from Experiment, copy it back to Experiment, and
			// verify it's still present on Control.

			tc.runInRepo(t, "git", "annex", "drop", "--from=Experiment", "--force", "foo")
			require.Equal(t, 0, countFilesRecursively(t, remoteStorage))
			require.False(t, findFileWithContents(t, remoteStorage, fooFileContents))

			tc.runInRepo(t, "git", "annex", "copy", "--to=Experiment", "foo")
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			tc.runInRepo(t, "git", "annex", "fsck", "--from=Control", "foo")
			require.Equal(t, 1, countFilesRecursively(t, remoteStorage))
			require.True(t, findFileWithContents(t, remoteStorage, fooFileContents))

			// Drop the file from Control.

			tc.runInRepo(t, "git", "annex", "drop", "--from=Control", "--force", "foo")
			require.Equal(t, 0, countFilesRecursively(t, remoteStorage))
			require.False(t, findFileWithContents(t, remoteStorage, fooFileContents))
		})
	}
}

func TestEndToEndParallelTransfers(t *testing.T) {
	t.Parallel()
	skipE2eTestIfNecessary(t)

	tc := makeE2eTestingContext(t)
	tc.installRcloneGitannexSymlink(t)
	tc.installRcloneConfig(t)
	tc.createGitRepo(t)
	remoteStorage := filepath.Join(tc.tempDir, "remotePrefix")
	tc.runInRepo(t, "git", "annex", "initremote", "MyTestRemote",
		"type=external", "externaltype=rclone-builtin", "encryption=none",
		"rcloneremotename=MyRcloneRemote", "rcloneprefix="+remoteStorage,
		"rclonelayout=nodir")

	const fileCount = 8
	contents := make([][]byte, fileCount)
	for i := range contents {
		contents[i] = bytes.Repeat([]byte{byte(i)}, 256*1024)
		require.NoError(t, os.WriteFile(filepath.Join(tc.ephemeralRepoDir, fmt.Sprintf("file%d", i)), contents[i], 0600))
	}
	tc.runInRepo(t, "git", "annex", "add", ".")
	t.Cleanup(func() { tc.runInRepo(t, "git", "annex", "drop", "--force", ".") })
	tc.runInRepo(t, "git", "commit", "-m", "Add files")

	output := tc.runInRepo(t, "git", "annex", "copy", "--debug", "-J2", "--to=MyTestRemote", ".")
	checkAsyncTransfers(t, output, "STORE", fileCount)
	require.Equal(t, fileCount, countFilesRecursively(t, remoteStorage))
	tc.runInRepo(t, "git", "annex", "drop", "--force", ".")
	output = tc.runInRepo(t, "git", "annex", "copy", "--debug", "-J2", "--from=MyTestRemote", ".")
	checkAsyncTransfers(t, output, "RETRIEVE", fileCount)
	for i, want := range contents {
		got, err := os.ReadFile(filepath.Join(tc.ephemeralRepoDir, fmt.Sprintf("file%d", i)))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}
