// Getters and Setters for ConfigMap

package fs

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/rclone/rclone/fs/config/configmap"
)

// A configmap.Getter to read from the environment RCLONE_CONFIG_backend_option_name
type configEnvVars struct {
	configName string
	options    Options
}

// Get a config item from the environment variables if possible
func (c configEnvVars) Get(key string) (value string, ok bool) {
	envKey := ConfigToEnv(c.configName, key)
	value, ok = os.LookupEnv(envKey)
	if ok {
		opt := c.options.Get(key)
		Debugf(nil, "Setting %s=%s for %q from environment variable %s", key, RedactOptionValue(GetConfig(context.Background()), opt, value), c.configName, envKey)
	}
	return value, ok
}

// A configmap.Getter to read from the environment RCLONE_option_name
type optionEnvVars struct {
	prefix  string
	options Options
}

// Get a config item from the option environment variables if possible
func (oev optionEnvVars) Get(key string) (value string, ok bool) {
	opt := oev.options.Get(key)
	if opt == nil {
		return "", false
	}
	var envKey string
	if oev.prefix == "" {
		envKey = OptionToEnv(key)
	} else {
		envKey = OptionToEnv(oev.prefix + "-" + key)
	}
	value, ok = os.LookupEnv(envKey)
	if ok {
		Debugf(nil, "Setting %s %s=%s from environment variable %s", oev.prefix, key, RedactOptionValue(GetConfig(context.Background()), opt, value), envKey)
	} else if opt.NoPrefix {
		// For options with NoPrefix set, check without prefix too
		envKey := OptionToEnv(key)
		value, ok = os.LookupEnv(envKey)
		if ok {
			Debugf(nil, "Setting %s=%s for %s from environment variable %s", key, RedactOptionValue(GetConfig(context.Background()), opt, value), oev.prefix, envKey)
		}
	}
	return value, ok
}

// A configmap.Getter to read either the default value or the set
// value from the RegInfo.Options
type regInfoValues struct {
	options    Options
	useDefault bool
}

// override the values in configMap with the either the flag values or
// the default values
func (r *regInfoValues) Get(key string) (value string, ok bool) {
	opt := r.options.Get(key)
	// Return the value if it was explicitly set (e.g. a flag on the
	// command line, even when equal to the default) or if it differs
	// from the default (e.g. loaded from the environment as a flag
	// default by installFlag).
	if opt != nil && (r.useDefault || opt.IsSet() || !opt.IsDefault()) {
		return opt.String(), true
	}
	return "", false
}

// A configmap.Setter to write to the config file
type setConfigFile struct {
	section string
	options Options // if set, keys written must be one of these
	running bool    // set if the backend is running rather than being configured, so keys written should be marked Written
}

// Set a config item into the config file
//
// The item is only saved if the remote is defined in the config file,
// so remotes defined on the fly or with environment variables aren't
// written to it.
//
// Writing a key which isn't in options is an internal error as it
// won't be redacted or settable with flags or environment variables.
// It panics in tests so these are caught.
//
// A running backend writing a key whose option isn't marked Written
// is logged, and panics in tests, so the marking can be kept complete.
func (s setConfigFile) Set(key, value string) {
	section := s.section
	if s.options != nil {
		if opt := s.options.Get(key); opt == nil {
			msg := fmt.Sprintf("internal error: saving config %q in section %q which has no config option", key, section)
			if testing.Testing() {
				panic(msg)
			}
			Errorf(nil, "%s", msg)
		} else if s.running && !opt.Written {
			msg := fmt.Sprintf("internal error: saving config %q in section %q whose option isn't marked Written", key, section)
			if testing.Testing() {
				panic(msg)
			}
			Debugf(nil, "%s", msg)
		}
	}
	if !ConfigFileHasSection(section) {
		Debugf(nil, "Not saving config %q as section %q is not in the config file", key, section)
		return
	}
	Debugf(nil, "Saving config %q in section %q of the config file", key, section)
	err := ConfigFileSet(section, key, value)
	if err != nil {
		Errorf(nil, "Failed saving config %q in section %q of the config file: %v", key, section, err)
	}
}

// A configmap.Getter to read from the config file
type getConfigFile string

// Get a config item from the config file
func (section getConfigFile) Get(key string) (value string, ok bool) {
	value, ok = ConfigFileGet(string(section), key)
	// Ignore empty lines in the config file
	if value == "" {
		ok = false
	}
	return value, ok
}

// ConfigMap creates a configmap.Map from the Options, prefix and the
// configName passed in. If connectionStringConfig has any entries (it may be nil),
// then it will be added to the lookup with the highest priority.
//
// If options is nil then the returned configmap.Map should only be
// used for reading non backend specific parameters, such as "type".
//
// This can be used for global settings if prefix is "" and configName is ""
func ConfigMap(prefix string, options Options, configName string, connectionStringConfig configmap.Simple) (config *configmap.Map) {
	return configMap(prefix, options, configName, connectionStringConfig, false)
}

// configMap is ConfigMap with running set if the map is for a running
// backend rather than one being configured.
func configMap(prefix string, options Options, configName string, connectionStringConfig configmap.Simple, running bool) (config *configmap.Map) {
	// Create the config
	config = configmap.New()

	// Read the config, more specific to least specific

	// Config from connection string
	if len(connectionStringConfig) > 0 {
		config.AddGetter(connectionStringConfig, configmap.PriorityNormal)
	}

	// flag values
	if options != nil {
		config.AddGetter(&regInfoValues{options, false}, configmap.PriorityNormal)
	}

	// remote specific environment vars
	if configName != "" {
		config.AddGetter(configEnvVars{configName: configName, options: options}, configmap.PriorityNormal)
	}

	// backend specific environment vars
	if options != nil {
		config.AddGetter(optionEnvVars{prefix: prefix, options: options}, configmap.PriorityNormal)
	}

	// config file
	if configName != "" {
		config.AddGetter(getConfigFile(configName), configmap.PriorityConfig)
	}

	// default values
	if options != nil {
		config.AddGetter(&regInfoValues{options, true}, configmap.PriorityDefault)
	}

	// Set Config
	config.AddSetter(setConfigFile{section: configName, options: options, running: running})
	return config
}
