package fs

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// captureLog redirects the fs logger into a buffer and enables debug
// logging for the duration of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger := logger
	t.Cleanup(func() { logger = oldLogger })
	SetLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ci := GetConfig(context.Background())
	oldLevel := ci.LogLevel
	t.Cleanup(func() { ci.LogLevel = oldLevel })
	ci.LogLevel = LogLevelDebug
	return &buf
}

// TestConfigEnvVarsRedactsPassword checks that the value of a
// password config option set via the environment
// (RCLONE_CONFIG_backend_option) is not logged (see #5794).
func TestConfigEnvVarsRedactsPassword(t *testing.T) {
	t.Setenv("RCLONE_CONFIG_SRC_PASS", "obscured_pass")
	t.Setenv("RCLONE_CONFIG_SRC_HOST", "example.com")
	buf := captureLog(t)

	config := configEnvVars{
		configName: "src",
		options: Options{
			{Name: "pass", IsPassword: true},
			{Name: "host"},
		},
	}

	// The value is still returned to the caller...
	value, ok := config.Get("pass")
	assert.True(t, ok)
	assert.Equal(t, "obscured_pass", value)
	// ...but not logged
	assert.NotContains(t, buf.String(), "obscured_pass")

	// Non sensitive values are still logged
	buf.Reset()
	value, ok = config.Get("host")
	assert.True(t, ok)
	assert.Equal(t, "example.com", value)
	assert.Contains(t, buf.String(), "example.com")
}

// TestConfigEnvVarsDumpAuthShowsPassword checks that with --dump auth
// set the password value is still shown in the log for debugging.
func TestConfigEnvVarsDumpAuthShowsPassword(t *testing.T) {
	t.Setenv("RCLONE_CONFIG_SRC_PASS", "obscured_pass")
	buf := captureLog(t)
	ci := GetConfig(context.Background())
	oldDump := ci.Dump
	t.Cleanup(func() { ci.Dump = oldDump })
	ci.Dump = DumpAuth

	config := configEnvVars{
		configName: "src",
		options: Options{
			{Name: "pass", IsPassword: true},
		},
	}
	_, ok := config.Get("pass")
	assert.True(t, ok)
	assert.Contains(t, buf.String(), "obscured_pass")
}

// TestOptionEnvVarsRedactsPassword checks that the value of a
// password option set via the environment (RCLONE_backend_option) is
// not logged (see #5794).
func TestOptionEnvVarsRedactsPassword(t *testing.T) {
	t.Setenv("RCLONE_SFTP_PASS", "obscured_pass")
	buf := captureLog(t)

	oev := optionEnvVars{
		prefix:  "sftp",
		options: Options{{Name: "pass", IsPassword: true}},
	}
	value, ok := oev.Get("pass")
	assert.True(t, ok)
	assert.Equal(t, "obscured_pass", value)
	assert.NotContains(t, buf.String(), "obscured_pass")
}

// TestSetConfigFileOnlyExistingSection checks that config is only
// saved to sections which exist in the config file.
func TestSetConfigFileOnlyExistingSection(t *testing.T) {
	oldHasSection, oldSet := ConfigFileHasSection, ConfigFileSet
	t.Cleanup(func() { ConfigFileHasSection, ConfigFileSet = oldHasSection, oldSet })
	ConfigFileHasSection = func(section string) bool { return section == "remote" }
	saved := map[string]string{}
	ConfigFileSet = func(section, key, value string) error {
		saved[section+"."+key] = value
		return nil
	}

	setConfigFile{section: "remote"}.Set("key", "value")
	setConfigFile{section: ":backend"}.Set("key", "value")
	setConfigFile{section: "envremote"}.Set("key", "value")

	assert.Equal(t, map[string]string{"remote.key": "value"}, saved)
}

// TestSetConfigFileUndefinedKey checks that saving a key with no
// config option is caught.
func TestSetConfigFileUndefinedKey(t *testing.T) {
	oldHasSection, oldSet := ConfigFileHasSection, ConfigFileSet
	t.Cleanup(func() { ConfigFileHasSection, ConfigFileSet = oldHasSection, oldSet })
	ConfigFileHasSection = func(section string) bool { return true }
	saved := map[string]string{}
	ConfigFileSet = func(section, key, value string) error {
		saved[section+"."+key] = value
		return nil
	}

	s := setConfigFile{section: "remote", options: Options{{Name: "token"}}}
	s.Set("token", "value")
	assert.PanicsWithValue(t, `internal error: saving config "undefined" in section "remote" which has no config option`, func() {
		s.Set("undefined", "value")
	})

	// With no options any key may be saved
	setConfigFile{section: "remote"}.Set("anything", "value")

	assert.Equal(t, map[string]string{"remote.token": "value", "remote.anything": "value"}, saved)
}

// TestSetConfigFileWritten checks that a running backend saving a key
// whose option isn't marked Written is caught.
func TestSetConfigFileWritten(t *testing.T) {
	oldHasSection, oldSet := ConfigFileHasSection, ConfigFileSet
	t.Cleanup(func() { ConfigFileHasSection, ConfigFileSet = oldHasSection, oldSet })
	ConfigFileHasSection = func(section string) bool { return true }
	saved := map[string]string{}
	ConfigFileSet = func(section, key, value string) error {
		saved[section+"."+key] = value
		return nil
	}
	options := Options{{Name: "token", Written: true}, {Name: "user"}}

	running := setConfigFile{section: "remote", options: options, running: true}
	running.Set("token", "value")
	assert.PanicsWithValue(t, `internal error: saving config "user" in section "remote" whose option isn't marked Written`, func() {
		running.Set("user", "value")
	})

	// The config wizard may save any option
	setConfigFile{section: "remote", options: options}.Set("user", "value")

	assert.Equal(t, map[string]string{"remote.token": "value", "remote.user": "value"}, saved)
}
