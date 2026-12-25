//go:build !linux

package onedrive

import (
	"crypto/rsa"
	"errors"
)

func newTPMSigner(uint32, *rsa.PublicKey) (certificateSignFunc, error) {
	return nil, errors.New("linux-tpm requires Linux")
}
