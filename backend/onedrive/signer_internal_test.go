package onedrive

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCertificateKeySelector(t *testing.T) {
	for _, tc := range []struct {
		value string
		os    string
		want  certificateKey
	}{
		{"linux-tpm:0x81000001", "linux", certificateKey{provider: "linux-tpm", handle: 0x81000001}},
		{"windows-tpm:user:Test", "windows", certificateKey{provider: "windows-tpm", name: "Test"}},
		{"windows-tpm:machine:App:01", "windows", certificateKey{provider: "windows-tpm", name: "App:01", machine: true}},
		{"macos-keychain:Test Ü:02", "darwin", certificateKey{provider: "macos-keychain", name: "Test Ü:02"}},
	} {
		k, err := parseCertificateKey(tc.value)
		require.NoError(t, err)
		assert.Equal(t, tc.want, k)
		if runtime.GOOS != tc.os {
			_, err = k.signer(&rsa.PublicKey{})
			assert.ErrorContains(t, err, "requires")
		}
	}
	for _, value := range []string{"", "pem", "linux-tpm:", "linux-tpm:0x82000000",
		"windows-tpm:system:app", "windows-tpm:machine", "windows-tpm:user:key\x00name",
		"macos-keychain:", "macos-keychain:bad\nlabel", "windows-tpm:user:  "} {
		_, err := parseCertificateKey(value)
		assert.Error(t, err, value)
	}
}

func TestCertificateAssertion(t *testing.T) {
	path, public := testCertificate(t, false)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	cert, rest := pem.Decode(data)
	block, _ := pem.Decode(rest)
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	require.NoError(t, err)
	m := certificateConfig(path)
	clientID := m["client_id"]
	audience := authEndpoint[regionUS] + "/" + m["tenant"] + tokenPath
	hash := sha256.Sum256(cert.Bytes)
	signer := func(digest []byte) ([]byte, error) {
		return rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	}
	get := certificateAssertion(clientID, audience, cert.Bytes, public, signer)
	var seen sync.Map
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			raw, err := get(t.Context())
			if !assert.NoError(t, err) {
				return
			}
			claims := new(jwt.RegisteredClaims)
			token, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return public, nil },
				jwt.WithValidMethods([]string{"PS256"}), jwt.WithIssuer(clientID), jwt.WithSubject(clientID),
				jwt.WithAudience(audience), jwt.WithIssuedAt(), jwt.WithExpirationRequired())
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, "JWT", token.Header["typ"])
			assert.Equal(t, base64.RawURLEncoding.EncodeToString(hash[:]), token.Header["x5t#S256"])
			assert.NotEmpty(t, claims.ID)
			_, duplicate := seen.LoadOrStore(claims.ID, true)
			assert.False(t, duplicate)
			if assert.NotNil(t, claims.NotBefore) && assert.NotNil(t, claims.IssuedAt) {
				assert.Equal(t, claims.IssuedAt, claims.NotBefore)
				assert.Equal(t, 5*time.Minute, claims.ExpiresAt.Sub(claims.IssuedAt.Time))
			}
		})
	}
	wg.Wait()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	raw, err := get(canceled)
	assert.Empty(t, raw)
	assert.ErrorIs(t, err, context.Canceled)

	for name, sign := range map[string]certificateSignFunc{
		"device error":      func([]byte) ([]byte, error) { return nil, errors.New("unavailable") },
		"invalid signature": func([]byte) ([]byte, error) { return []byte("invalid"), nil },
		"wrong salt length": func(digest []byte) ([]byte, error) {
			return rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest, &rsa.PSSOptions{SaltLength: 20})
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := certificateAssertion(clientID, audience, cert.Bytes, public, sign)(t.Context())
			assert.Error(t, err)
			assert.Empty(t, raw)
		})
	}
}
