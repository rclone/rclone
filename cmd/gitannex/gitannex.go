// Package gitannex provides the "gitannex" command, which enables [git-annex]
// to communicate with rclone by implementing the [external special remote
// protocol]. The protocol is line delimited and spoken over stdin and stdout.
//
// # Milestones
//
// (Tracked in [issue #7625].)
//
//  1. ✅ Minimal support for the [external special remote protocol]. Tested on
//     "local", "drive", and "dropbox" backends.
//  2. ✅ Concurrent jobs using the ASYNC protocol extension.
//  3. Support the [simple export interface]. This will enable `git-annex
//     export` functionality.
//  4. Once the draft is finalized, support import/export interface.
//
// [git-annex]: https://git-annex.branchable.com/
// [external special remote protocol]: https://git-annex.branchable.com/design/external_special_remote_protocol/
// [simple export interface]: https://git-annex.branchable.com/design/external_special_remote_protocol/export_and_import_appendix/
// [issue #7625]: https://github.com/rclone/rclone/issues/7625
package gitannex

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/exitcode"
	"github.com/spf13/cobra"
)

const subcommandName string = "gitannex"
const uniqueCommandName string = "git-annex-remote-rclone-builtin"

//go:embed gitannex.md
var gitannexHelp string

func init() {
	os.Args = maybeTransformArgs(os.Args)
	cmd.Root.AddCommand(command)
}

// maybeTransformArgs returns a modified version of `args` with the "gitannex"
// subcommand inserted when `args` indicates that the program was executed as
// "git-annex-remote-rclone-builtin". One way this can happen is when rclone is
// invoked via symlink. Otherwise, returns `args`.
func maybeTransformArgs(args []string) []string {
	if len(args) == 0 || filepath.Base(args[0]) != uniqueCommandName {
		return args
	}
	newArgs := make([]string, 0, len(args)+1)
	newArgs = append(newArgs, args[0])
	newArgs = append(newArgs, subcommandName)
	newArgs = append(newArgs, args[1:]...)
	return newArgs
}

// server contains this command's current state.
type server struct {
	session *session

	// When true, the remote name may be a backend or include options. Only for
	// use by tests.
	allowConnectionStrings bool

	extensionInfo                bool
	extensionAsync               bool
	extensionGetGitRemoteName    bool
	extensionUnavailableResponse bool

	configsOnce            sync.Once
	configErr              error
	configsDone            bool
	configPrefix           string
	configRcloneRemoteName string
	configRcloneLayout     string
}

func (s *server) run() error {
	return s.session.run(s.handleRequest, s.handleExtensions)
}

func (s *server) handleRequest(j *job, message *messageParser) error {
	command, err := message.nextSpaceDelimitedParameter()
	if err != nil {
		return fmt.Errorf("failed to parse command")
	}

	switch command {
	//
	// Git-annex requires that these requests are supported.
	//
	case "INITREMOTE":
		err = s.handleInitRemote(j)
	case "PREPARE":
		err = s.handlePrepare(j)
	case "EXPORTSUPPORTED":
		// Indicate that we do not support exports.
		j.reply("EXPORTSUPPORTED-FAILURE")
	case "TRANSFER":
		err = s.handleTransfer(j, message)
	case "CHECKPRESENT":
		err = s.handleCheckPresent(j, message)
	case "REMOVE":
		err = s.handleRemove(j, message)

	//
	// These requests are optional.
	//
	case "LISTCONFIGS":
		s.handleListConfigs(j)
	case "GETCOST":
		// Git-annex wants to know the "cost" of using this remote. It
		// probably depends on the backend we will be using, but let's just
		// consider this an "expensive remote" per git-annex's
		// Config/Cost.hs.
		j.reply("COST 200")
	case "GETAVAILABILITY":
		// Indicate that this is a cloud service.
		j.reply("AVAILABILITY GLOBAL")
	case "CLAIMURL", "CHECKURL", "WHEREIS", "GETINFO":
		j.reply("UNSUPPORTED-REQUEST")
	default:
		if j.async {
			j.reply("UNSUPPORTED-REQUEST")
		} else {
			err = fmt.Errorf("received unexpected message from git-annex: %s", message.line)
		}
	}
	return err
}

// Idempotently handle an incoming INITREMOTE message. This should perform
// one-time setup operations for the remote, such as validating or rejecting
// config values. We may receive the INITREMOTE message again in later sessions,
// e.g. when the same git-annex remote is initialized in a different repository.
// However, we are *not* guaranteed to receive the INITREMOTE message once per
// session, so do not mutate state here and expect it to always be available in
// other handler functions.
func (s *server) handleInitRemote(j *job) error {
	if err := s.queryConfigs(j); err != nil {
		return fmt.Errorf("failed to get configs: %w", err)
	}

	if err := validateRemoteName(s.configRcloneRemoteName, s.allowConnectionStrings); err != nil {
		j.reply(fmt.Sprintf("INITREMOTE-FAILURE %s", err))
		return fmt.Errorf("failed to init remote: %w", err)
	}

	if mode := parseLayoutMode(s.configRcloneLayout); mode == layoutModeUnknown {
		err := fmt.Errorf("unknown layout mode: %s", s.configRcloneLayout)
		j.reply(fmt.Sprintf("INITREMOTE-FAILURE %s", err))
		return fmt.Errorf("failed to init remote: %w", err)
	}

	j.reply("INITREMOTE-SUCCESS")
	return nil
}

func (s *server) mustSetConfigValue(id configID, value string) {
	switch id {
	case configRemoteName:
		s.configRcloneRemoteName = value
	case configPrefix:
		s.configPrefix = value
	case configLayout:
		s.configRcloneLayout = value
	default:
		panic(fmt.Errorf("unhandled configId: %v", id))
	}
}

// Query git-annex for config values.
func (s *server) queryConfigs(j *job) error {
	s.configsOnce.Do(func() {
		if s.configsDone {
			return
		}

		values := make(map[configID]string, len(requiredConfigs))
		// Send a "GETCONFIG" message for each required config and parse git-annex's
		// "VALUE" response.
	queryNextConfig:
		for _, config := range requiredConfigs {
			// Try each of the config's names in sequence, starting with the
			// canonical name.
			for _, configName := range config.names {
				value, err := j.queryConfig(configName)
				if err != nil {
					s.configErr = err
					return
				}

				if value != "" {
					values[config.id] = value
					continue queryNextConfig
				}
			}
			if config.defaultValue == "" {
				s.configErr = fmt.Errorf("did not receive a non-empty config value for %q", config.getCanonicalName())
				return
			}
			values[config.id] = config.defaultValue
		}
		for id, value := range values {
			s.mustSetConfigValue(id, value)
		}

		s.configsDone = true
	})
	return s.configErr
}

func (s *server) handlePrepare(j *job) error {
	if err := s.queryConfigs(j); err != nil {
		j.reply("PREPARE-FAILURE Error getting configs")
		return fmt.Errorf("error getting configs: %w", err)
	}
	j.reply("PREPARE-SUCCESS")
	return nil
}

// Git-annex is asking us to return the list of settings that we use. Keep this
// in sync with `handlePrepare()`.
func (s *server) handleListConfigs(j *job) {
	for _, config := range requiredConfigs {
		j.sendMsg(fmt.Sprintf("CONFIG %s %s", config.getCanonicalName(), config.fullDescription()))
	}
	j.reply("CONFIGEND")
}

// operationError reports a file operation failure already sent to git-annex.
type operationError struct {
	err error
}

func (e *operationError) Error() string {
	return e.err.Error()
}

func (e *operationError) Unwrap() error {
	return e.err
}

func operationFailed(err error) error {
	return &operationError{err: err}
}

func (s *server) handleTransfer(j *job, message *messageParser) error {
	argMode, err := message.nextSpaceDelimitedParameter()
	if err != nil {
		j.reply("TRANSFER-FAILURE failed to parse direction")
		return fmt.Errorf("malformed arguments for TRANSFER: %w", err)
	}
	argKey, err := message.nextSpaceDelimitedParameter()
	if err != nil {
		j.reply("TRANSFER-FAILURE failed to parse key")
		return fmt.Errorf("malformed arguments for TRANSFER: %w", err)
	}
	argFile := message.finalParameter()
	if argFile == "" {
		j.reply("TRANSFER-FAILURE failed to parse file path")
		return errors.New("failed to parse file path")
	}

	if err := s.queryConfigs(j); err != nil {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s failed to get configs", argMode, argKey))
		return fmt.Errorf("error getting configs: %w", err)
	}

	layout := parseLayoutMode(s.configRcloneLayout)
	if layout == layoutModeUnknown {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s", argKey))
		return operationFailed(fmt.Errorf("error parsing layout mode: %q", s.configRcloneLayout))
	}

	if err := validateRemoteName(s.configRcloneRemoteName, s.allowConnectionStrings); err != nil {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s %s", argMode, argKey, err))
		return fmt.Errorf("remote name is not valid: %w", err)
	}

	remoteFsString, err := buildFsString(j.queryDirhash, layout, argKey, s.configRcloneRemoteName, s.configPrefix)
	if err != nil {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s", argKey))
		return fmt.Errorf("error building fs string: %w", err)
	}

	remoteFs, err := cache.Get(j.ctx, remoteFsString)
	if err != nil {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s failed to get remote fs", argMode, argKey))
		return operationFailed(err)
	}

	localDir := filepath.Dir(argFile)
	localFs, err := cache.Get(j.ctx, localDir)
	if err != nil {
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s failed to get local fs", argMode, argKey))
		return operationFailed(fmt.Errorf("failed to get local fs: %w", err))
	}

	remoteFileName := argKey
	localFileName := filepath.Base(argFile)

	switch argMode {
	case "STORE":
		err = operations.CopyFile(j.ctx, remoteFs, localFs, remoteFileName, localFileName)
		if err != nil {
			j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s failed to copy file: %s", argMode, argKey, err))
			return operationFailed(err)
		}

	case "RETRIEVE":
		err = operations.CopyFile(j.ctx, localFs, remoteFs, localFileName, remoteFileName)
		// It is non-fatal when retrieval fails because the file is missing on
		// the remote.
		if err == fs.ErrorObjectNotFound {
			j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s not found", argMode, argKey))
			return nil
		}
		if err != nil {
			j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s failed to copy file: %s", argMode, argKey, err))
			return operationFailed(err)
		}

	default:
		j.reply(fmt.Sprintf("TRANSFER-FAILURE %s %s unrecognized mode", argMode, argKey))
		return fmt.Errorf("received malformed TRANSFER mode: %v", argMode)
	}

	j.reply(fmt.Sprintf("TRANSFER-SUCCESS %s %s", argMode, argKey))
	return nil
}

func (s *server) handleCheckPresent(j *job, message *messageParser) error {
	argKey := message.finalParameter()
	if argKey == "" {
		return errors.New("failed to parse response for CHECKPRESENT")
	}

	if err := s.queryConfigs(j); err != nil {
		j.reply(fmt.Sprintf("CHECKPRESENT-FAILURE %s failed to get configs", argKey))
		return fmt.Errorf("error getting configs: %s", err)
	}

	layout := parseLayoutMode(s.configRcloneLayout)
	if layout == layoutModeUnknown {
		j.reply(fmt.Sprintf("CHECKPRESENT-FAILURE %s", argKey))
		return operationFailed(fmt.Errorf("error parsing layout mode: %q", s.configRcloneLayout))
	}

	if err := validateRemoteName(s.configRcloneRemoteName, s.allowConnectionStrings); err != nil {
		j.reply(fmt.Sprintf("CHECKPRESENT-UNKNOWN %s %s", argKey, err))
		return fmt.Errorf("remote name is not valid: %w", err)
	}

	remoteFsString, err := buildFsString(j.queryDirhash, layout, argKey, s.configRcloneRemoteName, s.configPrefix)
	if err != nil {
		j.reply(fmt.Sprintf("CHECKPRESENT-FAILURE %s", argKey))
		return fmt.Errorf("error building fs string: %w", err)
	}

	remoteFs, err := cache.Get(j.ctx, remoteFsString)
	if err != nil {
		j.reply(fmt.Sprintf("CHECKPRESENT-UNKNOWN %s failed to get remote fs", argKey))
		return operationFailed(err)
	}

	_, err = remoteFs.NewObject(j.ctx, argKey)
	if err == fs.ErrorObjectNotFound {
		j.reply(fmt.Sprintf("CHECKPRESENT-FAILURE %s", argKey))
		return nil
	}
	if err != nil {
		j.reply(fmt.Sprintf("CHECKPRESENT-UNKNOWN %s error finding file", argKey))
		return operationFailed(err)
	}

	j.reply(fmt.Sprintf("CHECKPRESENT-SUCCESS %s", argKey))
	return nil
}

func (s *server) handleRemove(j *job, message *messageParser) error {
	argKey := message.finalParameter()
	if argKey == "" {
		return errors.New("failed to parse key for REMOVE")
	}

	if err := s.queryConfigs(j); err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s failed to get configs", argKey))
		return fmt.Errorf("error getting configs: %w", err)
	}

	layout := parseLayoutMode(s.configRcloneLayout)
	if layout == layoutModeUnknown {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s", argKey))
		return operationFailed(fmt.Errorf("error parsing layout mode: %q", s.configRcloneLayout))
	}

	if err := validateRemoteName(s.configRcloneRemoteName, s.allowConnectionStrings); err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s %s", argKey, err))
		return fmt.Errorf("remote name is not valid: %w", err)
	}

	remoteFsString, err := buildFsString(j.queryDirhash, layout, argKey, s.configRcloneRemoteName, s.configPrefix)
	if err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s", argKey))
		return fmt.Errorf("error building fs string: %w", err)
	}

	remoteFs, err := cache.Get(j.ctx, remoteFsString)
	if err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s", argKey))
		return operationFailed(fmt.Errorf("error getting remote fs: %w", err))
	}

	fileObj, err := remoteFs.NewObject(j.ctx, argKey)
	// It is non-fatal when removal fails because the file is missing on the
	// remote.
	if errors.Is(err, fs.ErrorObjectNotFound) {
		j.reply(fmt.Sprintf("REMOVE-SUCCESS %s", argKey))
		return nil
	}
	if err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s error getting new fs object: %s", argKey, err))
		return operationFailed(fmt.Errorf("error getting new fs object: %w", err))
	}
	if err := operations.DeleteFile(j.ctx, fileObj); err != nil {
		j.reply(fmt.Sprintf("REMOVE-FAILURE %s error deleting file", argKey))
		return operationFailed(fmt.Errorf("error deleting file: %q", argKey))
	}
	j.reply(fmt.Sprintf("REMOVE-SUCCESS %s", argKey))
	return nil
}

func (s *server) handleExtensions(message *messageParser) bool {
	for {
		extension, err := message.nextSpaceDelimitedParameter()
		if err != nil {
			break
		}
		switch extension {
		case "INFO":
			s.extensionInfo = true
		case "ASYNC":
			s.extensionAsync = true
		case "GETGITREMOTENAME":
			s.extensionGetGitRemoteName = true
		case "UNAVAILABLERESPONSE":
			s.extensionUnavailableResponse = true
		}
	}
	return s.extensionAsync
}

var command = &cobra.Command{
	Aliases: []string{uniqueCommandName},
	Use:     subcommandName,
	Short:   "Speaks with git-annex over stdin/stdout.",
	Long:    strings.TrimSpace(gitannexHelp),
	Annotations: map[string]string{
		"versionIntroduced": "v1.67.0",
	},
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(0, 0, command, args)

		s := server{
			session: newStdioSession(),
		}
		runCommand(s.session, func() error {
			if err := s.run(); err != nil {
				return err
			}
			// Keep inherited logging and exit hooks inside the same grace period.
			cmd.Root.PersistentPostRun(command, args)
			return nil
		})
	},
	// The inherited hook is executed under supervision in Run.
	PersistentPostRun: func(*cobra.Command, []string) {},
}

// runCommand is the only boundary allowed to terminate an unreclaimed session.
func runCommand(s *session, run func() error) {
	sigpipe := make(chan os.Signal, 1)
	signal.Notify(sigpipe, syscall.SIGPIPE)
	defer signal.Stop(sigpipe)
	s.reportErrors = true
	supervised := make(chan struct{})
	runReturned := make(chan struct{})
	go func() {
		defer close(supervised)
		<-s.stopping
		s.mu.Lock()
		deadline := s.deadline
		s.mu.Unlock()
		timer := time.NewTimer(max(time.Until(deadline), 0))
		defer timer.Stop()
		cleaned, returned := s.done, runReturned
		for cleaned != nil || returned != nil {
			select {
			case <-cleaned:
				cleaned = nil
			case <-returned:
				returned = nil
			case <-timer.C:
				// Both completions may already be ready when the timer is selected.
				select {
				case <-runReturned:
					s.mu.Lock()
					complete := s.state == sessionEnded && !s.timedOut && s.cleanupErr == nil
					s.mu.Unlock()
					if complete {
						return
					}
				default:
				}
				// Logging and exit hooks may be blocked by the same failed dependency.
				os.Exit(exitcode.UncategorizedError)
			}
		}
	}()
	err := run()
	s.mu.Lock()
	deadline := s.deadline
	s.mu.Unlock()
	if err != nil || !time.Now().Before(deadline) {
		os.Exit(exitcode.UncategorizedError)
	}
	close(runReturned)
	<-supervised
}
