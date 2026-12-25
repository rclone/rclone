//go:build !darwin

package onedrive

import (
	"crypto/rsa"
	"errors"
)

func newKeychainSigner(string, *rsa.PublicKey) (certificateSignFunc, error) {
	return nil, errors.New("macos-keychain requires macOS")
}
