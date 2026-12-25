//go:build !windows

package onedrive

import (
	"crypto/rsa"
	"errors"
)

func newWindowsTPMSigner(string, bool, *rsa.PublicKey) (certificateSignFunc, error) {
	return nil, errors.New("windows-tpm requires Windows")
}
