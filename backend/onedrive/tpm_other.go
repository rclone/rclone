//go:build !linux

package onedrive

import (
	"crypto/rsa"
	"errors"
)

func newTPMSigner(uint32, *rsa.PublicKey) (tpmSignFunc, error) {
	return nil, errors.New("client_certificate_tpm requires Linux")
}
