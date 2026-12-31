package onedrive

import (
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
)

const keychainUTF8 = 0x08000100 // kCFStringEncodingUTF8

type cfRange struct{ location, length int }

// Security.framework may share a key reference across simultaneous lookups.
// Serialize setting its interaction policy with using the key.
var keychainMu sync.Mutex

// Security.framework and CoreFoundation use opaque, reference-counted handles.
type keychainAPI struct {
	lib             uintptr
	lookup          func(uintptr, string) *uintptr
	release         func(uintptr)
	stringCreate    func(uintptr, string, uint32) uintptr
	dictCreate      func(uintptr, []uintptr, []uintptr, int, uintptr, uintptr) uintptr
	typeID          func(uintptr) uintptr
	arrayTypeID     func() uintptr
	keyTypeID       func() uintptr
	arrayCount      func(uintptr) int
	arrayValue      func(uintptr, int) uintptr
	dataCreate      func(uintptr, []byte, int) uintptr
	dataLength      func(uintptr) int
	dataGetBytes    func(uintptr, cfRange, []byte)
	copyMatching    func(uintptr, *uintptr) int32
	setParameter    func(uintptr, uintptr, uintptr, uintptr) bool
	copyPublicKey   func(uintptr) uintptr
	copyExternal    func(uintptr, uintptr) uintptr
	createSignature func(uintptr, uintptr, uintptr, uintptr) uintptr
}

var loadKeychain = sync.OnceValues(func() (*keychainAPI, error) {
	lib, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_LOCAL|purego.RTLD_NOW)
	if err != nil {
		return nil, err
	}
	k := &keychainAPI{lib: lib}
	for name, fn := range map[string]any{
		"dlsym":                            &k.lookup,
		"CFRelease":                        &k.release,
		"CFStringCreateWithCString":        &k.stringCreate,
		"CFDictionaryCreate":               &k.dictCreate,
		"CFGetTypeID":                      &k.typeID,
		"CFArrayGetTypeID":                 &k.arrayTypeID,
		"SecKeyGetTypeID":                  &k.keyTypeID,
		"CFArrayGetCount":                  &k.arrayCount,
		"CFArrayGetValueAtIndex":           &k.arrayValue,
		"CFDataCreate":                     &k.dataCreate,
		"CFDataGetLength":                  &k.dataLength,
		"CFDataGetBytes":                   &k.dataGetBytes,
		"SecItemCopyMatching":              &k.copyMatching,
		"SecKeySetParameter":               &k.setParameter,
		"SecKeyCopyPublicKey":              &k.copyPublicKey,
		"SecKeyCopyExternalRepresentation": &k.copyExternal,
		"SecKeyCreateSignature":            &k.createSignature,
	} {
		symbol, err := purego.Dlsym(lib, name)
		if err != nil {
			_ = purego.Dlclose(lib)
			return nil, fmt.Errorf("macOS Keychain requires %s: %w", name, err)
		}
		purego.RegisterFunc(fn, symbol)
	}
	return k, nil
})

// Framework constants are exported as pointers to CF object references.
func (k *keychainAPI) constant(name string) uintptr {
	if p := k.lookup(k.lib, name); p != nil {
		return *p
	}
	return 0
}

func (k *keychainAPI) dictionary(attrs map[string]uintptr) (uintptr, error) {
	keys, values := make([]uintptr, 0, len(attrs)), make([]uintptr, 0, len(attrs))
	for name, value := range attrs {
		key := k.constant(name)
		if key == 0 || value == 0 {
			return 0, fmt.Errorf("missing macOS Keychain attribute or value for %s", name)
		}
		keys, values = append(keys, key), append(values, value)
	}
	// All keys and values outlive this immutable dictionary.
	dict := k.dictCreate(0, keys, values, len(keys), 0, 0)
	if dict == 0 {
		return 0, errors.New("failed to create macOS Keychain query")
	}
	return dict, nil
}

func (k *keychainAPI) bytes(data uintptr) []byte {
	out := make([]byte, k.dataLength(data))
	k.dataGetBytes(data, cfRange{0, len(out)}, out)
	return out
}

func (k *keychainAPI) publicKey(private uintptr) (*rsa.PublicKey, error) {
	public := k.copyPublicKey(private)
	if public == 0 {
		return nil, errors.New("macOS Keychain public key unavailable")
	}
	defer k.release(public)
	der := k.copyExternal(public, 0)
	if der == 0 {
		return nil, errors.New("failed to read the macOS Keychain public key")
	}
	defer k.release(der)
	return x509.ParsePKCS1PublicKey(k.bytes(der))
}

func newKeychainSigner(label string, key *rsa.PublicKey) (certificateSignFunc, error) {
	k, err := loadKeychain()
	if err != nil {
		return nil, err
	}
	return k.signer(label, key)
}

func (k *keychainAPI) signer(label string, key *rsa.PublicKey) (certificateSignFunc, error) {
	if _, err := k.useKey(label, key, nil); err != nil {
		return nil, err
	}
	return func(digest []byte) ([]byte, error) {
		if len(digest) != sha256.Size {
			return nil, errors.New("PS256 requires a SHA-256 digest")
		}
		return k.useKey(label, key, digest)
	}, nil
}

// Resolve and validate the key for each assertion. A nil digest only checks the key.
func (k *keychainAPI) useKey(label string, key *rsa.PublicKey, digest []byte) ([]byte, error) {
	keychainMu.Lock()
	defer keychainMu.Unlock()
	name := k.stringCreate(0, label, keychainUTF8)
	if name == 0 {
		return nil, errors.New("invalid macOS Keychain label")
	}
	defer k.release(name)
	noUI := k.constant("kSecUseAuthenticationUIFail")
	query, err := k.dictionary(map[string]uintptr{
		"kSecClass":               k.constant("kSecClassKey"),
		"kSecAttrKeyClass":        k.constant("kSecAttrKeyClassPrivate"),
		"kSecAttrKeyType":         k.constant("kSecAttrKeyTypeRSA"),
		"kSecAttrLabel":           name,
		"kSecMatchLimit":          k.constant("kSecMatchLimitAll"),
		"kSecReturnRef":           k.constant("kCFBooleanTrue"),
		"kSecUseAuthenticationUI": noUI,
	})
	if err != nil {
		return nil, err
	}
	defer k.release(query)
	var matches uintptr
	switch status := k.copyMatching(query, &matches); status {
	case -25300: // errSecItemNotFound
		return nil, errors.New("macOS Keychain RSA private key not found")
	case -25308: // errSecInteractionNotAllowed
		return nil, errors.New("macOS Keychain lookup requires user interaction")
	case 0:
	default:
		return nil, fmt.Errorf("macOS Keychain RSA private key lookup failed (OSStatus %d)", status)
	}
	if matches == 0 {
		return nil, errors.New("macOS Keychain returned no result")
	}
	defer k.release(matches)
	if k.typeID(matches) != k.arrayTypeID() {
		return nil, errors.New("macOS Keychain returned an invalid result")
	}
	if k.arrayCount(matches) != 1 {
		return nil, errors.New("macOS Keychain label must identify one RSA private key, check for multiple matches")
	}
	private := k.arrayValue(matches, 0)
	if private == 0 || k.typeID(private) != k.keyTypeID() {
		return nil, errors.New("macOS Keychain returned an invalid key reference")
	}
	// Classic file-based keychains require the UI policy on the key itself.
	// Fail closed if Security.framework cannot enforce it for this key.
	if !k.setParameter(private, k.constant("kSecUseAuthenticationUI"), noUI, 0) {
		return nil, errors.New("cannot disable user interaction for the macOS Keychain key")
	}
	pub, err := k.publicKey(private)
	if err != nil {
		return nil, err
	}
	if !key.Equal(pub) {
		return nil, errors.New("macOS Keychain key does not match the client certificate")
	}
	if digest == nil {
		return nil, nil
	}
	algorithm := k.constant("kSecKeyAlgorithmRSASignatureDigestPSSSHA256")
	if algorithm == 0 {
		return nil, errors.New("macOS Keychain PS256 algorithm unavailable")
	}
	data := k.dataCreate(0, digest, len(digest))
	if data == 0 {
		return nil, errors.New("failed to allocate macOS Keychain digest")
	}
	defer k.release(data)
	sig := k.createSignature(private, algorithm, data, 0)
	if sig == 0 {
		return nil, errors.New("macOS Keychain PS256 signing failed, check non-interactive key access")
	}
	defer k.release(sig)
	return k.bytes(sig), nil
}
