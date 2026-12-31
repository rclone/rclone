package onedrive

import (
	"testing"

	"github.com/google/go-tpm/tpm2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTPMKey(t *testing.T) {
	_, key := testCertificate(t, false)
	params := &tpm2.TPMSRSAParms{
		KeyBits: 2048,
		Scheme:  tpm2.TPMTRSAScheme{Scheme: tpm2.TPMAlgNull},
	}
	public := tpm2.TPMTPublic{
		Type: tpm2.TPMAlgRSA,
		ObjectAttributes: tpm2.TPMAObject{
			FixedTPM: true, FixedParent: true, SensitiveDataOrigin: true,
			SignEncrypt: true, UserWithAuth: true, NoDA: true,
		},
		Parameters: tpm2.NewTPMUPublicParms(tpm2.TPMAlgRSA, params),
		Unique:     tpm2.NewTPMUPublicID(tpm2.TPMAlgRSA, &tpm2.TPM2BPublicKeyRSA{Buffer: key.N.Bytes()}),
	}
	require.NoError(t, checkTPMKey(&public, key))
	_, other := testCertificate(t, false)
	assert.ErrorContains(t, checkTPMKey(&public, other), "does not match")
	for name, modify := range map[string]func(*tpm2.TPMAObject){
		"migratable": func(a *tpm2.TPMAObject) { a.FixedTPM = false },
		"movable":    func(a *tpm2.TPMAObject) { a.FixedParent = false },
		"imported":   func(a *tpm2.TPMAObject) { a.SensitiveDataOrigin = false },
		"restricted": func(a *tpm2.TPMAObject) { a.Restricted = true },
		"decryption": func(a *tpm2.TPMAObject) { a.Decrypt = true },
		"lockout":    func(a *tpm2.TPMAObject) { a.NoDA = false },
		"policy":     func(a *tpm2.TPMAObject) { a.UserWithAuth = false },
		"X509 only":  func(a *tpm2.TPMAObject) { a.X509Sign = true },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := public
			modify(&invalid.ObjectAttributes)
			assert.Error(t, checkTPMKey(&invalid, key))
		})
	}
	params.Scheme.Scheme = tpm2.TPMAlgRSASSA
	assert.ErrorContains(t, checkTPMKey(&public, key), "RSA-PSS")
	params.Scheme.Scheme = tpm2.TPMAlgRSAPSS
	pss := &tpm2.TPMSSigSchemeRSAPSS{HashAlg: tpm2.TPMAlgSHA384}
	params.Scheme.Details = tpm2.NewTPMUAsymScheme(tpm2.TPMAlgRSAPSS, pss)
	assert.ErrorContains(t, checkTPMKey(&public, key), "SHA-256")
	pss.HashAlg = tpm2.TPMAlgSHA256
	assert.NoError(t, checkTPMKey(&public, key))
}
