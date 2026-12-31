package genautocomplete

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd"
	_ "github.com/rclone/rclone/cmd/copy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompletionBash(t *testing.T) {
	tempFile, err := os.CreateTemp("", "completion_bash")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	bashCommandDefinition.Run(bashCommandDefinition, []string{tempFile.Name()})

	bs, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(bs))
}

func TestBashRemoteCompletion(t *testing.T) {
	// Run the real completion command in a fresh process for each request.
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "__completeNoDesc" {
		os.Args = append([]string{"rclone"}, os.Args[3:]...)
		cmd.Main()
		os.Exit(0)
	}

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	script := filepath.Join(dir, "completion.bash")
	require.NoError(t, writeBashCompletion(script))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "my config.conf"), []byte("[cloud]\ntype = local\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Some file"), nil, 0600))
	for _, name := range []string{"My Folder", "Unsafe$HOME", "Unsafe'quote"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0700))
	}

	const run = `
for file in /usr/share/bash-completion/bash_completion /opt/homebrew/share/bash-completion/bash_completion /usr/local/share/bash-completion/bash_completion; do
    if [[ -r $file ]]; then
        source "$file"
        break
    fi
done
source "$1"
exe=$2
rclone() { "$exe" -test.run=^TestBashRemoteCompletion$ -- "$@"; }
COMP_WORDS=(rclone --config "$3" copy --progress)
if [[ $4 == cloud:* ]]; then
    COMP_WORDS+=(cloud : "${4#*:}")
else
    COMP_WORDS+=("$4")
fi
COMP_CWORD=$((${#COMP_WORDS[@]} - 1))
COMP_LINE="rclone --config $3 copy --progress $4"
COMP_POINT=${#COMP_LINE}
COMP_TYPE=9
# Minimal fallback for systems without bash-completion.
if ! declare -F _init_completion >/dev/null; then
    _get_comp_words_by_ref() {
        words=("${COMP_WORDS[@]}")
        cword=$COMP_CWORD
        if [[ ${words[cword-1]} == : ]]; then
            ((cword-=2))
            words[cword]+=":${words[cword+2]}"
        fi
        cur=${words[cword]}
        prev=${words[cword-1]}
    }
fi
__start_rclone
printf '%s' "${COMPREPLY[@]}"
`
	for _, test := range []struct {
		config, input, want string
	}{
		{`"my config.conf"`, `"cloud:My F`, "cloud:My Folder/"},
		{`'my config.conf'`, `'cloud:My F`, "cloud:My Folder/"},
		{`"my config.conf"`, `cloud:"My F`, "My Folder/"},
		{`my\ config.conf`, `cloud:'My F`, "My Folder/"},
		{`"my "config.conf`, `cloud:"Some`, "Some file"},
		{`"my config.conf"`, "cloud:My", `My\ Folder/`},
		{`"my config.conf"`, `cloud:"Unsafe`, "Unsafe'quote/"},
		{`"my config.conf"`, `cloud:'Unsafe`, "Unsafe$HOME/"},
	} {
		t.Run(test.input, func(t *testing.T) {
			command := exec.Command(bash, "-c", run, "bash", script, exe, test.config, test.input)
			command.Dir = dir
			command.Env = append(os.Environ(), "RCLONE_CONFIG="+os.DevNull)
			out, err := command.Output()
			require.NoError(t, err)
			assert.Equal(t, test.want, string(out))
		})
	}
}

func TestCompletionBashStdout(t *testing.T) {
	originalStdout := os.Stdout
	tempFile, err := os.CreateTemp("", "completion_zsh")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	os.Stdout = tempFile
	defer func() { os.Stdout = originalStdout }()

	bashCommandDefinition.Run(bashCommandDefinition, []string{"-"})

	output, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(output))
}

func TestCompletionZsh(t *testing.T) {
	tempFile, err := os.CreateTemp("", "completion_zsh")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	zshCommandDefinition.Run(zshCommandDefinition, []string{tempFile.Name()})

	bs, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(bs))
}

func TestCompletionZshStdout(t *testing.T) {
	originalStdout := os.Stdout
	tempFile, err := os.CreateTemp("", "completion_zsh")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	os.Stdout = tempFile
	defer func() { os.Stdout = originalStdout }()

	zshCommandDefinition.Run(zshCommandDefinition, []string{"-"})
	output, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(output))
}

func TestCompletionFish(t *testing.T) {
	tempFile, err := os.CreateTemp("", "completion_fish")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	fishCommandDefinition.Run(fishCommandDefinition, []string{tempFile.Name()})

	bs, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(bs))
}

func TestCompletionFishStdout(t *testing.T) {
	originalStdout := os.Stdout
	tempFile, err := os.CreateTemp("", "completion_zsh")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	os.Stdout = tempFile
	defer func() { os.Stdout = originalStdout }()

	fishCommandDefinition.Run(fishCommandDefinition, []string{"-"})

	output, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(output))
}

func TestCompletionPowershell(t *testing.T) {
	tempFile, err := os.CreateTemp("", "completion_powershell")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	powershellCommandDefinition.Run(powershellCommandDefinition, []string{tempFile.Name()})

	bs, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(bs))
	// The generated script must force UTF-8 output decoding so that non-ASCII
	// remote names are not corrupted on non-UTF-8 PowerShell hosts.
	assert.Contains(t, string(bs), powerShellUTF8Fix)
}

func TestCompletionPowershellStdout(t *testing.T) {
	originalStdout := os.Stdout
	tempFile, err := os.CreateTemp("", "completion_powershell")
	assert.NoError(t, err)
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempFile.Name())
	}()

	os.Stdout = tempFile
	defer func() { os.Stdout = originalStdout }()

	powershellCommandDefinition.Run(powershellCommandDefinition, []string{"-"})

	output, err := os.ReadFile(tempFile.Name())
	assert.NoError(t, err)
	assert.NotEmpty(t, string(output))
	assert.Contains(t, string(output), powerShellUTF8Fix)
}

func TestPatchPowerShellCompletion(t *testing.T) {
	t.Run("injects the encoding fix before the invoke line", func(t *testing.T) {
		script := "before\n    " + powerShellInvokeLine + "\nafter\n"
		got := patchPowerShellCompletion(script)
		// The fix is inserted on its own line, sharing the indentation of the
		// invoke line, immediately before it.
		want := "before\n    " + powerShellUTF8Fix + "\n    " + powerShellInvokeLine + "\nafter\n"
		assert.Equal(t, want, got)
		assert.Less(t, strings.Index(got, powerShellUTF8Fix), strings.Index(got, powerShellInvokeLine))
	})

	t.Run("leaves the script unchanged when the invoke line is absent", func(t *testing.T) {
		script := "some other script\nwithout the expected line\n"
		assert.Equal(t, script, patchPowerShellCompletion(script))
	})
}
