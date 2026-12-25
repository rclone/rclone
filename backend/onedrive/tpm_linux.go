package onedrive

import (
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/google/go-tpm/tpm2"
	"github.com/google/go-tpm/tpm2/transport"
	"github.com/google/go-tpm/tpm2/transport/linuxtpm"
)

func openTPM() (transport.TPMCloser, error) {
	const path = "/dev/tpmrm0"
	t, err := linuxtpm.Open(path)
	if !errors.Is(err, linuxtpm.ErrFileIsNotDevice) {
		return t, err
	}
	// A virtual TPM can expose a Unix socket at the device path.
	// Bound both connection setup and the command if the emulator stalls.
	const timeout = 10 * time.Second
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return transport.FromReadWriteCloser(conn), nil
}

func checkTPMKey(public *tpm2.TPMTPublic, key *rsa.PublicKey) error {
	attr := public.ObjectAttributes
	if !attr.FixedTPM || !attr.FixedParent || !attr.SensitiveDataOrigin {
		return errors.New("TPM signing key must be generated and fixed in this TPM")
	}
	if !attr.SignEncrypt || attr.Restricted || attr.Decrypt || attr.X509Sign || !attr.UserWithAuth {
		return errors.New("TPM mode requires an unrestricted signing-only key with user authorization")
	}
	// Never attempt empty authorization against a key that can trigger TPM lockout.
	if !attr.NoDA {
		return errors.New("TPM mode requires a dedicated key with empty authorization and the noDA attribute")
	}
	pub, err := tpm2.Pub(*public)
	if err != nil || !key.Equal(pub) {
		return errors.New("TPM key does not match the client certificate")
	}
	params, err := public.Parameters.RSADetail()
	if err != nil {
		return err
	}
	if params.Scheme.Scheme != tpm2.TPMAlgNull {
		scheme, err := params.Scheme.Details.RSAPSS()
		if err != nil || scheme.HashAlg != tpm2.TPMAlgSHA256 {
			return errors.New("TPM key must support RSA-PSS with SHA-256")
		}
	}
	return nil
}

func newTPMSigner(handle uint32, key *rsa.PublicKey) (certificateSignFunc, error) {
	t, err := openTPM()
	if err != nil {
		return nil, fmt.Errorf("failed to open TPM: %w", err)
	}
	defer func() { _ = t.Close() }()
	h := tpm2.TPMHandle(handle)
	read, err := (tpm2.ReadPublic{ObjectHandle: h}).Execute(t)
	if err != nil {
		return nil, fmt.Errorf("failed to read TPM handle 0x%08x: %w", handle, err)
	}
	public, err := read.OutPublic.Contents()
	if err != nil {
		return nil, fmt.Errorf("invalid TPM public area: %w", err)
	}
	if err := checkTPMKey(public, key); err != nil {
		return nil, err
	}
	return func(digest []byte) ([]byte, error) {
		// Give each concurrent request its own connection and authorization session.
		device, err := openTPM()
		if err != nil {
			return nil, fmt.Errorf("failed to open TPM: %w", err)
		}
		defer func() { _ = device.Close() }()
		result, err := (tpm2.Sign{
			KeyHandle: tpm2.AuthHandle{Handle: h, Name: read.Name, Auth: tpm2.PasswordAuth(nil)},
			Digest:    tpm2.TPM2BDigest{Buffer: digest},
			InScheme: tpm2.TPMTSigScheme{
				Scheme: tpm2.TPMAlgRSAPSS,
				Details: tpm2.NewTPMUSigScheme(tpm2.TPMAlgRSAPSS,
					&tpm2.TPMSSchemeHash{HashAlg: tpm2.TPMAlgSHA256}),
			},
			Validation: tpm2.TPMTTKHashCheck{Tag: tpm2.TPMSTHashCheck, Hierarchy: tpm2.TPMRHNull},
		}).Execute(device)
		if err != nil {
			return nil, fmt.Errorf("TPM PS256 signing failed: %w", err)
		}
		sig, err := result.Signature.Signature.RSAPSS()
		if err != nil {
			return nil, err
		}
		return sig.Sig.Buffer, nil
	}, nil
}
