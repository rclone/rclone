package config

import (
	"context"
	"errors"
	"os"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
)

func init() {
	rc.Add(rc.Call{
		Path:  "config/unlock",
		Fn:    rcConfigPassword,
		Title: "Unlock the config file.",
		Help: `
Unlocks the config file if it is locked.

Parameters:

- 'configPassword' - password to unlock the config file

A good idea is to disable AskPassword before making this call
`,
	})
}

// Unlock the config file
// A good idea is to disable AskPassword before making this call
func rcConfigPassword(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	configPass, err := in.GetString("configPassword")
	if err != nil {
		var err2 error
		configPass, err2 = in.GetString("config_password") // backwards compat
		if err2 != nil {
			return nil, err
		}
	}
	if SetConfigPassword(configPass) != nil {
		return nil, errors.New("failed to set config password")
	}
	return nil, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/dump",
		Fn:    rcDump,
		Title: "Dumps the config file.",
		Help: `
Returns a JSON object:
- key: value

Where keys are remote names and values are the config parameters.

See the [config dump](/commands/rclone_config_dump/) command for more information on the above.
`,
	})
}

// Return the config file dump
func rcDump(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	return DumpRcBlob(), nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/get",
		Fn:    rcGet,
		Title: "Get a remote in the config file.",
		Help: `
Parameters:

- name - name of remote to get

See the [config dump](/commands/rclone_config_dump/) command for more information on the above.
`,
	})
}

// Return the config file get
func rcGet(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	return DumpRcRemote(name), nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/listremotes",
		Fn:    rcListRemotes,
		Title: "Lists the remotes in the config file and defined in environment variables.",
		Help: `
This takes the following parameters:

- long - set to true to return an object for each remote instead of its name

Returns
- remotes - array of remote names, or if long is set, array of objects with
    - name - name of the remote
    - type - type of the remote, e.g. "s3"
    - source - where the remote is defined: "file" or "environment"
    - description - description of the remote

The objects are the same as those output by "rclone listremotes --long --json".

See the [listremotes](/commands/rclone_listremotes/) command for more information on the above.
`,
	})
}

// Return the a list of remotes in the config file
// including any defined by environment variables.
func rcListRemotes(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	long, err := in.GetBool("long")
	if rc.NotErrParamNotFound(err) {
		return nil, err
	}
	if long {
		remotes := GetRemotes()
		if remotes == nil {
			remotes = []Remote{}
		}
		return rc.Params{"remotes": remotes}, nil
	}
	remoteNames := GetRemoteNames()
	if remoteNames == nil {
		remoteNames = []string{}
	}
	out = rc.Params{
		"remotes": remoteNames,
	}
	return out, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/providers",
		Fn:    rcProviders,
		Title: "Shows how providers are configured in the config file.",
		Help: `
Returns a JSON object:
- providers - array of objects, one for each backend, with these keys
    - Name - name of the backend, used as the type in the config file
    - Description - description of the backend
    - Prefix - prefix for the backend's command line flags
    - Options - array of Option blocks for the backend's config
    - CommandHelp - array of backend commands, each with Name, Short, Long and Opts
    - Aliases - other names this backend is known by
    - Hide - set if this backend shouldn't be shown in the configurator
    - MetadataInfo - help about the metadata this backend supports, with System and Help keys, or null
    - Overview - object describing the backend, e.g. its Tier, Features and Hashes

See the [config providers](/commands/rclone_config_providers/) command
for more information on the above.

Note that the Options blocks are in the same format as returned by
"options/info". They are described in the
[option blocks](#option-blocks) section.
`,
	})
}

// Return the config file providers
func rcProviders(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	out = rc.Params{
		"providers": fs.Registry,
	}
	return out, nil
}

func init() {
	for _, name := range []string{"create", "update", "password"} {
		extraHelp := ""
		if name == "create" {
			extraHelp = "- type - type of the new remote\n"
		}
		if name == "create" || name == "update" {
			extraHelp += `- opt - a dictionary of options to control the configuration
    - obscure - declare passwords are plain and need obscuring
    - noObscure - declare passwords are already obscured and don't need obscuring
    - noOutput - don't print anything to stdout
    - nonInteractive - don't interact with a user, return questions
    - continue - continue the config process with an answer
    - all - ask all the config questions not just the post config ones
    - state - state to restart with - used with continue
    - result - result to restart with - used with continue
`
		}
		rc.Add(rc.Call{
			Path: "config/" + name,
			Fn: func(ctx context.Context, in rc.Params) (rc.Params, error) {
				return rcConfig(ctx, in, name)
			},
			Title: name + " the config for a remote.",
			Help: `This takes the following parameters:

- name - name of remote
- parameters - a map of \{ "key": "value" \} pairs
` + extraHelp + `
Options which run a program, marked Exec in options/info, can't be
set this way, nor can a name_transform which runs one in an
override.* or global.* key, unless --exec-allow allows the program.

See the [config ` + name + `](/commands/rclone_config_` + name + `/) command for more information on the above.`,
		})
	}
}

// Manipulate the config file
func rcConfig(ctx context.Context, in rc.Params, what string) (out rc.Params, err error) {
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	parameters := rc.Params{}
	err = in.GetStruct("parameters", &parameters)
	if err != nil {
		return nil, err
	}
	var opt UpdateRemoteOpt
	err = in.GetStruct("opt", &opt)
	if err != nil && !rc.IsErrParamNotFound(err) {
		return nil, err
	}
	// Backwards compatibility
	if value, err := in.GetBool("obscure"); err == nil {
		opt.Obscure = value
	}
	if value, err := in.GetBool("noObscure"); err == nil {
		opt.NoObscure = value
	}
	var configOut *fs.ConfigOut
	switch what {
	case "create":
		remoteType, typeErr := in.GetString("type")
		if typeErr != nil {
			return nil, typeErr
		}
		configOut, err = CreateRemote(ctx, name, remoteType, parameters, opt)
	case "update":
		configOut, err = UpdateRemote(ctx, name, parameters, opt)
	case "password":
		err = PasswordRemote(ctx, name, parameters)
	default:
		err = errors.New("unknown rcConfig type")
	}
	if err != nil {
		return nil, err
	}
	if !opt.NonInteractive {
		return nil, nil
	}
	if configOut == nil {
		configOut = &fs.ConfigOut{}
	}
	err = rc.Reshape(&out, configOut)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/delete",
		Fn:    rcDelete,
		Title: "Delete a remote in the config file.",
		Help: `
Parameters:

- name - name of remote to delete

See the [config delete](/commands/rclone_config_delete/) command for more information on the above.
`,
	})
}

// Return the config file delete
func rcDelete(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	DeleteRemote(name)
	return nil, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/rename",
		Fn:    rcRename,
		Title: "Rename a remote in the config file.",
		Help: `
Parameters:

- name - name of remote to rename
- newName - new name for the remote

The keys of the remote are kept unchanged.

See the [config rename](/commands/rclone_config_rename/) command for more information on the above.
`,
	})
}

// Rename a remote in the config file
func rcRename(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	newName, err := in.GetString("newName")
	if err != nil {
		return nil, err
	}
	return nil, RenameRemoteTo(name, newName)
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/unset",
		Fn:    rcUnset,
		Title: "Unset keys in a remote in the config file.",
		Help: `
Parameters:

- name - name of remote
- keys - a list of key names to remove

Returns:

- removed - a list of the keys that were actually removed

See the [config unset](/commands/rclone_config_unset/) command for more information on the above.
`,
	})
}

// Remove keys from a remote in the config file
func rcUnset(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	var keys []string
	err = in.GetStruct("keys", &keys)
	if err != nil {
		return nil, err
	}
	removed, err := UnsetRemote(name, keys...)
	if err != nil {
		return nil, err
	}
	return rc.Params{"removed": removed}, nil
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/setpath",
		Fn:    rcSetPath,
		Title: "Set the path of the config file",
		Help: `
Parameters:

- path - path to the config file to use
`,
	})
}

// Set the config file path
func rcSetPath(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	path, err := in.GetString("path")
	if err != nil {
		return nil, err
	}
	err = SetConfigPath(path)
	return nil, err
}

func init() {
	rc.Add(rc.Call{
		Path:  "config/paths",
		Fn:    rcPaths,
		Title: "Reads the config file path and other important paths.",
		Help: `
Returns a JSON object with the following keys:

- config: path to config file
- cache: path to root of cache directory
- temp: path to root of temporary directory

Eg

    {
        "cache": "/home/USER/.cache/rclone",
        "config": "/home/USER/.rclone.conf",
        "temp": "/tmp"
    }

See the [config paths](/commands/rclone_config_paths/) command for more information on the above.
`,
	})
}

// Set the config file path
func rcPaths(ctx context.Context, in rc.Params) (out rc.Params, err error) {
	return rc.Params{
		"config": GetConfigPath(),
		"cache":  GetCacheDir(),
		"temp":   os.TempDir(),
	}, nil
}
