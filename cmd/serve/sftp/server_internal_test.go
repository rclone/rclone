//go:build !plan9

package sftp

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestLoadAuthorizedKeys(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	key := string(ssh.MarshalAuthorizedKey(sshPub))

	for _, test := range []struct {
		name     string
		contents string
		want     int
	}{
		{"Key", key, 1},
		{"KeyThenComment", key + "# a comment\n", 1},
		{"CommentThenKey", "# a comment\n" + key, 1},
		{"OnlyComment", "# a comment\n", 0},
		{"Unparsable", "ssh-dss notakey\n", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "authorized_keys")
			require.NoError(t, os.WriteFile(path, []byte(test.contents), 0600))
			done := make(chan struct{})
			var (
				keys    map[string]struct{}
				loadErr error
			)
			go func() {
				defer close(done)
				keys, loadErr = loadAuthorizedKeys(path)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("loadAuthorizedKeys did not return")
			}
			require.NoError(t, loadErr)
			assert.Len(t, keys, test.want)
			if test.want > 0 {
				assert.Contains(t, keys, string(sshPub.Marshal()))
			}
		})
	}
}
