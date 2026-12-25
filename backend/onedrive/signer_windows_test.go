package onedrive

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowsTPMKey(t *testing.T) {
	modulus := make([]byte, 256)
	modulus[0], modulus[255] = 0x80, 1
	key := &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: 65537}
	blob := []byte{
		'R', 'S', 'A', '1', 0, 8, 0, 0, // magic and bit length
		3, 0, 0, 0, 0, 1, 0, 0, // exponent and modulus lengths
		0, 0, 0, 0, 0, 0, 0, 0, // no primes
		1, 0, 1,
	}
	blob = append(blob, modulus...)
	require.NoError(t, checkWindowsTPMKey(blob, key))
	for _, offset := range []int{0, 4, 8, 12, 16, 20, 26, 27} {
		bad := slices.Clone(blob)
		bad[offset] ^= 1
		assert.Error(t, checkWindowsTPMKey(bad, key), "offset %d", offset)
	}
	for _, size := range []int{0, 23, 24, 26, len(blob) - 1} {
		assert.Error(t, checkWindowsTPMKey(blob[:size], key), "length %d", size)
	}
	binary.LittleEndian.PutUint32(blob[8:], 0xffffffff)
	assert.Error(t, checkWindowsTPMKey(blob, key))
	_, err := newWindowsTPMSigner("invalid\x00name", false, key)
	assert.Error(t, err)
}

// TestWindowsTPMSign uses a provisioned test key and never contacts Entra.
func TestWindowsTPMSign(t *testing.T) {
	name := os.Getenv("RCLONE_TEST_WINDOWS_TPM_KEY")
	if name == "" {
		t.Skip("set RCLONE_TEST_WINDOWS_TPM_KEY and RCLONE_TEST_WINDOWS_TPM_CERT to test an existing TPM key")
	}
	data, err := os.ReadFile(os.Getenv("RCLONE_TEST_WINDOWS_TPM_CERT"))
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	require.True(t, ok)
	machine := os.Getenv("RCLONE_TEST_WINDOWS_TPM_MACHINE") == "1"
	wrong := *key
	wrong.E ^= 2
	_, err = newWindowsTPMSigner(name, machine, &wrong)
	require.ErrorContains(t, err, "does not match")
	sign, err := newWindowsTPMSigner(name, machine, key)
	require.NoError(t, err)
	_, err = sign(nil)
	require.Error(t, err)
	digest := sha256.Sum256([]byte("rclone OneDrive TPM signing test"))
	sig, err := sign(digest[:])
	require.NoError(t, err)
	require.NoError(t, rsa.VerifyPSS(key, crypto.SHA256, digest[:], sig,
		&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}))
}
