package gitannex

import (
	"fmt"
	"slices"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/fspath"
)

type configID int

const (
	configRemoteName configID = iota
	configPrefix
	configLayout
)

// configDefinition describes a configuration value required by this command. We
// use "GETCONFIG" messages to query git-annex for these values at runtime.
type configDefinition struct {
	id           configID
	names        []string
	description  string
	defaultValue string
}

const (
	defaultRclonePrefix = "git-annex-rclone"
	defaultRcloneLayout = "nodir"
)

var requiredConfigs = []configDefinition{
	{
		id:    configRemoteName,
		names: []string{"rcloneremotename", "target"},
		description: "Name of the rclone remote to use. " +
			"Must match a remote known to rclone. " +
			"(Note that rclone remotes are a distinct concept from git-annex remotes.)",
	},
	{
		id:    configPrefix,
		names: []string{"rcloneprefix", "prefix"},
		description: "Directory where rclone will write git-annex content. " +
			fmt.Sprintf("If not specified, defaults to %q. ", defaultRclonePrefix) +
			"This directory will be created on init if it does not exist.",
		defaultValue: defaultRclonePrefix,
	},
	{
		id:    configLayout,
		names: []string{"rclonelayout", "rclone_layout"},
		description: "Defines where, within the rcloneprefix directory, rclone will write git-annex content. " +
			fmt.Sprintf("Must be one of %v. ", allLayoutModes()) +
			fmt.Sprintf("If empty, defaults to %q.", defaultRcloneLayout),
		defaultValue: defaultRcloneLayout,
	},
}

func (c *configDefinition) getCanonicalName() string {
	if len(c.names) < 1 {
		panic(fmt.Errorf("configDefinition must have at least one name: %v", c))
	}
	return c.names[0]
}

// fullDescription returns a single-line, human-readable description for this
// config. The returned string begins with a list of synonyms and ends with
// `c.description`.
func (c *configDefinition) fullDescription() string {
	if len(c.names) <= 1 {
		return c.description
	}
	// Exclude the canonical name from the list of synonyms.
	synonyms := c.names[1:len(c.names)]
	commaSeparatedSynonyms := strings.Join(synonyms, ", ")
	return fmt.Sprintf("(synonyms: %s) %s", commaSeparatedSynonyms, c.description)
}

// validateRemoteName validates the "rcloneremotename" config that we receive
// from git-annex. It returns nil iff `value` is valid. Otherwise, it returns a
// descriptive error suitable for sending back to git-annex via stdout.
//
// The value is only valid when:
//  1. It is the exact name of an existing remote.
//  2. It is an fspath string that names an existing remote. It must not include
//     a path. (That's what the "rcloneprefix" config is for.)
//  3. allowConnectionStrings is set and it is an fspath string that names an
//     existing remote or a backend. The string may include options, but not a
//     path.
//
// git-annex shares the config with every clone of the repository, so the value
// may have been set by anyone who can push to it. Backends and options must not
// be accepted from there as they can run commands and read local files. They
// are only permitted for compatibility with [fstest].
func validateRemoteName(value string, allowConnectionStrings bool) error {
	remoteNames := config.GetRemoteNames()
	remoteExists := func(name string) bool {
		if slices.Contains(remoteNames, name) {
			return true
		}
		// [config.GetRemoteNames] lower-cases the names of remotes defined by
		// environment variables, but they can be used in any case.
		_, found := fs.ConfigMap("", nil, name, nil).Get("type")
		return found
	}
	// Check whether `value` is an exact match for an existing remote.
	//
	// If we checked whether [cache.Get] returns [fs.ErrorNotFoundInConfigFile],
	// we would incorrectly identify file names as valid remote names. We also
	// avoid [config.FileSections] because it will miss remotes that are defined
	// by environment variables.
	if remoteExists(value) {
		return nil
	}
	parsed, err := fspath.Parse(value)
	if err != nil {
		return fmt.Errorf("remote could not be parsed: %s", value)
	}
	if parsed.Path != "" {
		return fmt.Errorf("remote does not exist or incorrectly contains a path: %s", value)
	}
	if !allowConnectionStrings && (strings.HasPrefix(value, ":") || parsed.ConfigString != parsed.Name) {
		return fmt.Errorf("remote must be the name of a configured remote without options: %s", value)
	}
	// Now that we've established `value` is an fspath string that does not
	// include a path component, we only need to check whether it names an
	// existing remote or backend.
	if remoteExists(parsed.Name) {
		return nil
	}
	maybeBackend := strings.HasPrefix(value, ":")
	if !maybeBackend {
		return fmt.Errorf("remote does not exist: %s", value)
	}
	// Strip the leading colon before searching for the backend. For instance,
	// search for "local" instead of ":local". Note that `parsed.Name` already
	// omits any config options baked into the string.
	trimmedBackendName := strings.TrimPrefix(parsed.Name, ":")
	if _, err = fs.Find(trimmedBackendName); err != nil {
		return fmt.Errorf("backend does not exist: %s", trimmedBackendName)
	}
	return nil
}
