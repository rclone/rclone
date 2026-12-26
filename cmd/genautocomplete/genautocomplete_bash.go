package genautocomplete

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/spf13/cobra"
)

func init() {
	completionDefinition.AddCommand(bashCommandDefinition)
}

var bashCommandDefinition = &cobra.Command{
	Use:   "bash [output_file]",
	Short: `Output bash completion script for rclone.`,
	Long: `Generates a bash shell autocompletion script for rclone.

By default, when run without any arguments,

` + "```console" + `
rclone completion bash
` + "```" + `

the generated script will be written to

` + "```console" + `
/etc/bash_completion.d/rclone
` + "```" + `

and so rclone will probably need to be run as root, or with sudo.

If you supply a path to a file as the command line argument, then
the generated script will be written to that file, in which case
you should not need root privileges.

If output_file is "-", then the output will be written to stdout.

If you have installed the script into the default location, you
can logout and login again to use the autocompletion script.

Alternatively, you can source the script directly

` + "```console" + `
. /path/to/my_bash_completion_scripts/rclone
` + "```" + `

and the autocompletion functionality will be added to your
current shell.`,
	Run: func(command *cobra.Command, args []string) {
		cmd.CheckArgs(0, 1, command, args)
		out := "/etc/bash_completion.d/rclone"
		if len(args) > 0 {
			out = args[0]
		}
		if err := writeBashCompletion(out); err != nil {
			fs.Fatal(nil, fmt.Sprint(err))
		}
	},
}

func writeBashCompletion(out string) error {
	var buf strings.Builder
	if err := cmd.Root.GenBashCompletionV2(&buf, false); err != nil {
		return err
	}
	// Insert after bash-completion rejoins split colons and before Cobra
	// evaluates the command line, which fails on an unfinished quote.
	script := buf.String()
	hook := regexp.MustCompile(`(?m)^[ \t]*__rclone_get_completion_results[ \t]*$`)
	loc := hook.FindStringIndex(script)
	if loc == nil {
		return fmt.Errorf("cannot locate Cobra Bash completion hook")
	}
	script = script[:loc[0]] + quotedRemoteCompletion + script[loc[0]:]
	if out == "-" {
		_, err := os.Stdout.WriteString(script)
		return err
	}
	return os.WriteFile(out, []byte(script), 0666)
}

const quotedRemoteCompletion = `
    local remote="" path="" quote candidate
    local name=':?[[:alnum:]_.+@][[:alnum:]_.+@ -]*(,[^:/]+)?:'
    if [[ $cur =~ ^[\"\']$name ]]; then
        path=$cur
    elif [[ $cur =~ ^($name)[\"\'] ]]; then
        remote=${BASH_REMATCH[1]}
        path=${cur#"$remote"}
    fi
    quote=${path:0:1}
    if [[ -n $quote && ${path:1} != *"$quote"* && $cword -gt 0 ]]; then
        # Remove shell quoting from completed words without expanding input.
        local args=() word arg q ch i
        for word in "${words[@]:1:cword-1}"; do
            arg= q=
            for ((i=0; i<${#word}; i++)); do
                ch=${word:i:1}
                if [[ $ch == "$q" ]]; then
                    q=
                elif [[ -z $q && ( $ch == '"' || $ch == "'" ) ]]; then
                    q=$ch
                elif [[ $ch == \\ && $q != "'" ]]; then
                    (( ++i < ${#word} )) || return 0
                    ch=${word:i:1}
                    # Double quotes preserve backslashes before ordinary characters.
                    if [[ $q == '"' && $ch != [\$\\\"$'\140'] ]]; then
                        arg+=\\
                    fi
                    arg+=$ch
                else
                    arg+=$ch
                fi
            done
            [[ -z $q ]] || return 0
            args+=("$arg")
        done

        # Readline replaces only the text following the opening quote.
        path=$remote${path:1}
        COMPREPLY=()
        out=$("${words[0]}" __completeNoDesc "${args[@]}" "$path" 2>/dev/null) || return 0
        # Remote paths use Default or NoSpace. Reject errors and local filters.
        case ${out##*$'\n'} in
            :0) ;;
            :2) compopt -o nospace 2>/dev/null || : ;;
            *) return 0 ;;
        esac
        # Only offer names that can be inserted literally inside this quote.
        while IFS= read -r candidate; do
            [[ $candidate == "$path"* && $candidate != *"$quote"* ]] || continue
            # Avoid inserting expansions or escapes inside double quotes.
            if [[ $quote == '"' && $candidate == *[\$\\$'\140']* ]]; then
                continue
            fi
            COMPREPLY+=("${candidate#"$remote"}")
        done <<< "${out%$'\n'*}"
        return 0
    fi

`
