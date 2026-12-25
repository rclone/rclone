package onedrive

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"testing"

	"github.com/ebitengine/purego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeychainSigner(t *testing.T) {
	api, err := loadKeychain()
	require.NoError(t, err)
	k := *api
	var generate func(uintptr, uintptr) uintptr
	var array func(uintptr, []uintptr, int, uintptr) uintptr
	var get func(uintptr, uintptr) uintptr
	var equal func(uintptr, uintptr) bool
	purego.RegisterLibFunc(&generate, k.lib, "SecKeyCreateRandomKey")
	purego.RegisterLibFunc(&array, k.lib, "CFArrayCreate")
	purego.RegisterLibFunc(&get, k.lib, "CFDictionaryGetValue")
	purego.RegisterLibFunc(&equal, k.lib, "CFEqual")
	bits := k.stringCreate(0, "2048", keychainUTF8)
	require.NotZero(t, bits)
	defer k.release(bits)
	attrs, err := k.dictionary(map[string]uintptr{
		"kSecAttrKeyType":       k.constant("kSecAttrKeyTypeRSA"),
		"kSecAttrKeySizeInBits": bits,
		"kSecAttrIsPermanent":   k.constant("kCFBooleanFalse"),
	})
	require.NoError(t, err)
	defer k.release(attrs)
	private := generate(attrs, 0)
	require.NotZero(t, private)
	defer k.release(private)
	pub, err := k.publicKey(private)
	require.NoError(t, err)

	// Substitute only the Keychain lookup and UI policy. No persistent items are accessed.
	const label = "Testschlüssel"
	wantLabel := k.stringCreate(0, label, keychainUTF8)
	require.NotZero(t, wantLabel)
	defer k.release(wantLabel)
	keys := []uintptr{private}
	k.copyMatching = func(query uintptr, result *uintptr) int32 {
		for attr, value := range map[string]string{
			"kSecClass": "kSecClassKey", "kSecAttrKeyClass": "kSecAttrKeyClassPrivate",
			"kSecAttrKeyType": "kSecAttrKeyTypeRSA", "kSecMatchLimit": "kSecMatchLimitAll",
			"kSecReturnRef": "kCFBooleanTrue", "kSecUseAuthenticationUI": "kSecUseAuthenticationUIFail",
		} {
			assert.Equal(t, k.constant(value), get(query, k.constant(attr)), attr)
		}
		gotLabel := get(query, k.constant("kSecAttrLabel"))
		assert.True(t, gotLabel != 0 && equal(wantLabel, gotLabel))
		*result = array(0, keys, len(keys), 0)
		return 0
	}
	allow := true
	k.setParameter = func(key, name, value, _ uintptr) bool {
		assert.Equal(t, private, key)
		assert.Equal(t, k.constant("kSecUseAuthenticationUI"), name)
		assert.Equal(t, k.constant("kSecUseAuthenticationUIFail"), value)
		return allow
	}
	sign, err := k.signer(label, pub)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("test assertion"))
	sig, err := sign(hash[:])
	require.NoError(t, err)
	require.NoError(t, rsa.VerifyPSS(pub, crypto.SHA256, hash[:], sig,
		&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}))

	other := *pub
	other.E += 2
	_, err = k.signer(label, &other)
	assert.ErrorContains(t, err, "does not match")
	_, err = sign(hash[:20])
	assert.ErrorContains(t, err, "SHA-256")
	allow = false
	_, err = sign(hash[:])
	assert.ErrorContains(t, err, "interaction")
	keys = append(keys, private)
	_, err = sign(hash[:])
	assert.ErrorContains(t, err, "multiple")
	k.copyMatching = func(uintptr, *uintptr) int32 { return -25300 }
	_, err = sign(hash[:])
	assert.ErrorContains(t, err, "not found")
}
