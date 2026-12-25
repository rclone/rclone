package onedrive

import (
	"bytes"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ncryptPadPSS     = 0x08
	ncryptMachineKey = 0x20
	ncryptSilent     = 0x40
	rsaBlobHeader    = 24 // BCRYPT_RSAKEY_BLOB
)

var (
	ncrypt             = windows.NewLazySystemDLL("ncrypt.dll")
	ncryptOpenProvider = ncrypt.NewProc("NCryptOpenStorageProvider")
	ncryptOpenKey      = ncrypt.NewProc("NCryptOpenKey")
	ncryptExportKey    = ncrypt.NewProc("NCryptExportKey")
	ncryptSignHash     = ncrypt.NewProc("NCryptSignHash")
	ncryptFreeObject   = ncrypt.NewProc("NCryptFreeObject")
)

// checkWindowsTPMKey compares a BCRYPT_RSAPUBLIC_BLOB with the certificate.
// The header is little-endian, followed by big-endian exponent and modulus.
func checkWindowsTPMKey(blob []byte, key *rsa.PublicKey) error {
	expLen := len(blob) - rsaBlobHeader - key.Size()
	le := binary.LittleEndian
	if expLen < 1 || expLen > 8 || string(blob[:4]) != "RSA1" ||
		le.Uint32(blob[4:]) != uint32(key.N.BitLen()) ||
		le.Uint32(blob[8:]) != uint32(expLen) ||
		le.Uint32(blob[12:]) != uint32(key.Size()) || le.Uint64(blob[16:]) != 0 {
		return errors.New("Windows TPM RSA public key format or size does not match the client certificate")
	}
	modStart := rsaBlobHeader + expLen
	exponent := new(big.Int).SetBytes(blob[rsaBlobHeader:modStart])
	if exponent.Cmp(big.NewInt(int64(key.E))) != 0 || !bytes.Equal(blob[modStart:], key.N.Bytes()) {
		return errors.New("Windows TPM key does not match the client certificate")
	}
	return nil
}

func newWindowsTPMSigner(name string, machine bool, key *rsa.PublicKey) (certificateSignFunc, error) {
	keyName, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("invalid Windows TPM key name: %w", err)
	}
	for _, proc := range []*windows.LazyProc{ncryptOpenProvider, ncryptOpenKey, ncryptExportKey, ncryptSignHash, ncryptFreeObject} {
		if err := proc.Find(); err != nil {
			return nil, fmt.Errorf("Windows TPM provider unavailable: %w", err)
		}
	}
	flags := uintptr(ncryptSilent)
	if machine {
		flags |= ncryptMachineKey
	}
	if _, err := windowsTPMSign(keyName, flags, key, nil); err != nil {
		return nil, err
	}
	return func(digest []byte) ([]byte, error) {
		if len(digest) != sha256.Size {
			return nil, errors.New("Windows TPM requires a SHA-256 digest")
		}
		return windowsTPMSign(keyName, flags, key, digest)
	}, nil
}

// windowsTPMSign validates the opened key on each use in case it was replaced.
// A nil digest checks the configuration without requesting a signature.
func windowsTPMSign(name *uint16, flags uintptr, key *rsa.PublicKey, digest []byte) ([]byte, error) {
	var provider, handle uintptr
	providerName, _ := windows.UTF16PtrFromString("Microsoft Platform Crypto Provider")
	status, _, _ := ncryptOpenProvider.Call(uintptr(unsafe.Pointer(&provider)), uintptr(unsafe.Pointer(providerName)), 0)
	if status != 0 {
		return nil, fmt.Errorf("opening Microsoft Platform Crypto Provider failed: 0x%08x", uint32(status))
	}
	defer func() { _, _, _ = ncryptFreeObject.Call(provider) }()
	status, _, _ = ncryptOpenKey.Call(provider, uintptr(unsafe.Pointer(&handle)), uintptr(unsafe.Pointer(name)), 0, flags)
	if status != 0 {
		return nil, fmt.Errorf("opening Windows TPM key failed: 0x%08x", uint32(status))
	}
	defer func() { _, _, _ = ncryptFreeObject.Call(handle) }()

	// CNG public exponents are at most 64 bits.
	blob := make([]byte, rsaBlobHeader+8+key.Size())
	blobType, _ := windows.UTF16PtrFromString("RSAPUBLICBLOB")
	var size uint32
	status, _, _ = ncryptExportKey.Call(handle, 0, uintptr(unsafe.Pointer(blobType)), 0,
		uintptr(unsafe.Pointer(&blob[0])), uintptr(len(blob)), uintptr(unsafe.Pointer(&size)), ncryptSilent)
	if status != 0 {
		return nil, fmt.Errorf("reading Windows TPM RSA public key failed: 0x%08x", uint32(status))
	}
	if size > uint32(len(blob)) {
		return nil, errors.New("invalid Windows TPM RSA public key size")
	}
	if err := checkWindowsTPMKey(blob[:size], key); err != nil || digest == nil {
		return nil, err
	}

	algorithm, _ := windows.UTF16PtrFromString("SHA256")
	padding := struct { // BCRYPT_PSS_PADDING_INFO
		algorithm *uint16
		saltSize  uint32
	}{algorithm, sha256.Size}
	sig := make([]byte, key.Size())
	status, _, _ = ncryptSignHash.Call(handle, uintptr(unsafe.Pointer(&padding)),
		uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
		uintptr(unsafe.Pointer(&sig[0])), uintptr(len(sig)), uintptr(unsafe.Pointer(&size)), ncryptSilent|ncryptPadPSS)
	if status != 0 {
		return nil, fmt.Errorf("Windows TPM PS256 signing failed: 0x%08x", uint32(status))
	}
	if size != uint32(len(sig)) {
		return nil, errors.New("invalid Windows TPM signature size")
	}
	return sig, nil
}
