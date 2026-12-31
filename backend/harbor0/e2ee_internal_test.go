package harbor0

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/rclone/rclone/backend/harbor0/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vectors were made by the harbor0 apps' own code (packages/api-client/src/e2ee.ts).
type vectors struct {
	Master         string                 `json:"master"`
	Passphrase     api.PassphraseEnvelope `json:"passphrase"`
	PassphraseText string                 `json:"passphraseText"`
	Recovery       string                 `json:"recovery"`
	RecoveryEnv    api.RecoveryEnvelope   `json:"recoveryEnv"`
	Names          map[string]string      `json:"names"`
	Small          string                 `json:"small"`
	Empty          string                 `json:"empty"`
	BigHeader      string                 `json:"bigHeader"`
	BigSize        int64                  `json:"bigSize"`
	BigSha256      string                 `json:"bigSha256"`
	BigLastChunk   string                 `json:"bigLastChunk"`
}

func loadVectors(t *testing.T) (*vectors, *accountKeys) {
	data, err := os.ReadFile("testdata/e2ee-vectors.json")
	require.NoError(t, err)
	var v vectors
	require.NoError(t, json.Unmarshal(data, &v))
	master, err := b64.DecodeString(v.Master)
	require.NoError(t, err)
	return &v, newAccountKeys(master)
}

// pattern is the plaintext the vectors were sealed from.
func pattern(n int64) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i * 7 % 251)
	}
	return out
}

func decode(t *testing.T, s string) []byte {
	b, err := b64.DecodeString(s)
	require.NoError(t, err)
	return b
}

func TestUnlock(t *testing.T) {
	v, _ := loadVectors(t)
	master := decode(t, v.Master)
	got, err := unlockWithPassphrase(&v.Passphrase, v.PassphraseText)
	require.NoError(t, err)
	assert.Equal(t, master, got)
	_, err = unlockWithPassphrase(&v.Passphrase, "wrong")
	assert.ErrorIs(t, err, errWrongKey)

	got, err = unlockWithRecovery(&v.RecoveryEnv, v.Recovery)
	require.NoError(t, err)
	assert.Equal(t, master, got)
	// Typed loosely: lower case, spaces, O for 0.
	loose := bytes.ToLower([]byte(v.Recovery))
	loose = bytes.ReplaceAll(loose, []byte("-"), []byte(" "))
	loose = bytes.ReplaceAll(loose, []byte("0"), []byte("o"))
	got, err = unlockWithRecovery(&v.RecoveryEnv, string(loose))
	require.NoError(t, err)
	assert.Equal(t, master, got)
	_, err = unlockWithRecovery(&v.RecoveryEnv, "ABCD")
	assert.Error(t, err)
}

func TestNames(t *testing.T) {
	v, keys := loadVectors(t)
	for name, token := range v.Names {
		got, err := keys.encryptName(name)
		require.NoError(t, err)
		assert.Equal(t, token, got, name)
		assert.True(t, isEncryptedName(got))
		plain, err := keys.decryptName(token)
		require.NoError(t, err)
		// Names are stored NFC, whatever form they were given in.
		again, err := keys.encryptName(plain)
		require.NoError(t, err)
		assert.Equal(t, token, again)
	}
	_, err := keys.encryptName(string(bytes.Repeat([]byte("a"), maxNameBytes+1)))
	assert.ErrorIs(t, err, errNameLimit)
	_, err = keys.decryptName("h0e1.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	assert.ErrorIs(t, err, errCorrupt)
	assert.False(t, isEncryptedName("Taxes"))
}

func TestSizes(t *testing.T) {
	for _, n := range []int64{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 5} {
		assert.Equal(t, n, plainSize(encryptedSize(n)), n)
	}
	assert.Equal(t, int64(96), encryptedSize(0))
}

func TestDecryptVectors(t *testing.T) {
	v, keys := loadVectors(t)
	for _, stored := range []string{v.Small, v.Empty} {
		data := decode(t, stored)
		c, err := keys.openFileCipher(data)
		require.NoError(t, err)
		total := plainSize(int64(len(data)))
		out, err := io.ReadAll(c.decrypt(io.NopCloser(bytes.NewReader(data[headerSize:])), total, 0, total))
		require.NoError(t, err)
		assert.Equal(t, pattern(total), out)
	}
}

// The big vector: same header, so sealing here must give the apps' exact
// bytes, and reading any range must give the right plaintext.
func TestEncryptMatchesApps(t *testing.T) {
	v, keys := loadVectors(t)
	c, err := keys.openFileCipher(decode(t, v.BigHeader))
	require.NoError(t, err)
	plain := pattern(v.BigSize)
	stored, err := io.ReadAll(c.encrypt(bytes.NewReader(plain), v.BigSize))
	require.NoError(t, err)
	assert.Equal(t, encryptedSize(v.BigSize), int64(len(stored)))
	sum := sha256.Sum256(stored)
	assert.Equal(t, v.BigSha256, hex.EncodeToString(sum[:]))
	assert.Equal(t, decode(t, v.BigLastChunk), stored[headerSize+2*(chunkSize+tagSize):])

	for _, r := range [][2]int64{{0, v.BigSize}, {0, 1}, {chunkSize - 3, 10}, {chunkSize, chunkSize}, {2*chunkSize + 100, 1000}, {v.BigSize - 1, 1}} {
		start, end := storedRange(v.BigSize, r[0], r[1])
		got, err := io.ReadAll(c.decrypt(io.NopCloser(bytes.NewReader(stored[start:end])), v.BigSize, r[0], r[1]))
		require.NoError(t, err, r)
		assert.Equal(t, plain[r[0]:r[0]+r[1]], got, r)
	}

	// A changed byte, a missing last chunk or a wrong source size all fail.
	damaged := bytes.Clone(stored)
	damaged[headerSize+10] ^= 1
	_, err = io.ReadAll(c.decrypt(io.NopCloser(bytes.NewReader(damaged[headerSize:])), v.BigSize, 0, v.BigSize))
	assert.ErrorIs(t, err, errCorrupt)
	cut := stored[headerSize : headerSize+2*(chunkSize+tagSize)]
	_, err = io.ReadAll(c.decrypt(io.NopCloser(bytes.NewReader(cut)), 2*chunkSize, 0, 2*chunkSize))
	assert.ErrorIs(t, err, errCorrupt)
	_, err = io.ReadAll(c.encrypt(bytes.NewReader(plain[:chunkSize]), v.BigSize))
	assert.Error(t, err)
	_, err = io.ReadAll(c.encrypt(bytes.NewReader(plain), chunkSize))
	assert.Error(t, err)
}

func TestNewFileCipher(t *testing.T) {
	_, keys := loadVectors(t)
	c, err := keys.newFileCipher()
	require.NoError(t, err)
	stored, err := io.ReadAll(c.encrypt(bytes.NewReader([]byte("hello")), 5))
	require.NoError(t, err)
	opened, err := keys.openFileCipher(stored)
	require.NoError(t, err)
	out, err := io.ReadAll(opened.decrypt(io.NopCloser(bytes.NewReader(stored[headerSize:])), 5, 0, 5))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(out))
	other, err := keys.newFileCipher()
	require.NoError(t, err)
	assert.NotEqual(t, c.header, other.header)
}
