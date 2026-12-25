package onedrive

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type certificateSignFunc func(digest []byte) ([]byte, error)

// certificateKey selects one existing key in the named platform store.
type certificateKey struct {
	provider string
	name     string
	machine  bool
	handle   uint32
}

func parseCertificateKey(value string) (certificateKey, error) {
	provider, id, _ := strings.Cut(value, ":")
	k := certificateKey{provider: provider}
	switch provider {
	case "linux-tpm":
		handle, err := strconv.ParseUint(id, 0, 32)
		if err != nil || handle>>24 != 0x81 {
			return k, errors.New("client_certificate_key or client_certificate_tpm_handle must specify a persistent TPM handle (0x81000000 to 0x81ffffff)")
		}
		k.handle = uint32(handle)
		return k, nil
	case "windows-tpm":
		scope, name, _ := strings.Cut(id, ":")
		if scope != "user" && scope != "machine" {
			return k, errors.New("windows-tpm requires user or machine scope")
		}
		k.machine = scope == "machine"
		k.name = name
	case "macos-keychain":
		k.name = id
	default:
		return k, errors.New("client_certificate_key must start with linux-tpm:, windows-tpm: or macos-keychain:")
	}
	if strings.TrimSpace(k.name) == "" || strings.ContainsAny(k.name, "\x00\r\n") {
		return k, errors.New("client_certificate_key requires a valid key name or label")
	}
	return k, nil
}

func (k certificateKey) signer(key *rsa.PublicKey) (certificateSignFunc, error) {
	switch k.provider {
	case "linux-tpm":
		return newTPMSigner(k.handle, key)
	case "windows-tpm":
		return newWindowsTPMSigner(k.name, k.machine, key)
	case "macos-keychain":
		return newKeychainSigner(k.name, key)
	default:
		return nil, errors.New("unsupported client certificate key provider")
	}
}

func newPlatformCredential(data []byte, opt *Options, clientID string, options azcore.ClientOptions) (azcore.TokenCredential, error) {
	selector := opt.ClientCertificateKey
	if opt.ClientCertificateTPM {
		selector = "linux-tpm:" + opt.TPMKeyHandle
	}
	k, err := parseCertificateKey(selector)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSpace(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 || bytes.Count(data, []byte("-----BEGIN ")) != 1 {
		return nil, errors.New("platform signing requires a single PEM public certificate without a private key")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse client certificate: %w", err)
	}
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 {
		return nil, errors.New("platform signing requires an RSA certificate of at least 2048 bits")
	}
	sign, err := k.signer(key)
	if err != nil {
		return nil, err
	}
	audience := authEndpoint[opt.Region] + "/" + opt.Tenant + tokenPath
	assertion := certificateAssertion(clientID, audience, cert.Raw, key, sign)
	return azidentity.NewClientAssertionCredential(opt.Tenant, clientID, assertion,
		&azidentity.ClientAssertionCredentialOptions{ClientOptions: options})
}

// certificateAssertion creates an Entra client assertion on each SDK token request.
// https://learn.microsoft.com/entra/identity-platform/certificate-credentials
func certificateAssertion(clientID, audience string, der []byte, key *rsa.PublicKey, sign certificateSignFunc) func(context.Context) (string, error) {
	thumbprint := sha256.Sum256(der)
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return "", err
		}
		now := time.Now()
		token := jwt.NewWithClaims(jwt.SigningMethodPS256, jwt.MapClaims{
			"iss": clientID, "sub": clientID, "aud": audience, "jti": id.String(),
			"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		})
		token.Header["x5t#S256"] = base64.RawURLEncoding.EncodeToString(thumbprint[:])
		input, err := token.SigningString()
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(input))
		sig, err := sign(digest[:])
		if err != nil {
			return "", err
		}
		// Check the selected key and the 32-byte PSS salt required by PS256.
		err = rsa.VerifyPSS(key, crypto.SHA256, digest[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		if err != nil {
			return "", errors.New("signature does not match the certificate or PS256 parameters")
		}
		return input + "." + token.EncodeSegment(sig), nil
	}
}
