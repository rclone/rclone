package transform

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
)

// fs.NameTransformRunsProgram must agree with how entries are parsed,
// as the rc uses it to refuse entries which run a program
func TestNameTransformRunsProgram(t *testing.T) {
	for _, choice := range Algo(0).Choices() {
		for _, key := range []string{choice, strings.ToUpper(choice)} {
			for _, tag := range []string{"", "file,", "dir,", "all,"} {
				for _, value := range []string{"", "=x", "=x=y"} {
					entry := tag + key + value
					want := choice == "command"
					if tr, err := parse(entry); err == nil {
						assert.Equal(t, tr.key == ConvCommand, want, entry)
					}
					assert.Equal(t, want, fs.NameTransformRunsProgram(entry), entry)
				}
			}
		}
	}
}
