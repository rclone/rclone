package cryptomator

import (
	"crypto/aes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"

	aeswrap "github.com/NickBall/go-aes-key-wrap"
	"golang.org/x/crypto/scrypt"
	"golang.org/x/text/unicode/norm"
)

const (
	masterEncryptKeySize         = 32
	masterMacKeySize             = masterEncryptKeySize
	masterDefaultVersion         = 999
	masterDefaultScryptCostParam = 32 * 1024
	masterDefaultScryptBlockSize = 8
	masterDefaultScryptSaltSize  = 32

	maxScryptCostParam     = 1 << 20
	maxScryptBlockSize     = 64
	maxScryptWorkingMemory = 1 << 30
)

// masterKey is the master key for a Cryptomator vault, typically saved in masterkey.cryptomator at the root of the vault.
type masterKey struct {
	EncryptKey []byte
	MacKey     []byte
	Version    uint32
}

type encryptedMasterKey struct {
	ScryptSalt       []byte `json:"scryptSalt"`
	ScryptCostParam  int    `json:"scryptCostParam"`
	ScryptBlockSize  int    `json:"scryptBlockSize"`
	PrimaryMasterKey []byte `json:"primaryMasterKey"`
	HmacMasterKey    []byte `json:"hmacMasterKey"`

	// Deprecated: Vault format 8 no longer uses these fields.
	Version    uint32 `json:"version"`
	VersionMac []byte `json:"versionMac"`
}

// newMasterKey creates a new randomly initialized MasterKey.
func newMasterKey() (m masterKey, err error) {
	m.EncryptKey = make([]byte, masterEncryptKeySize)
	m.MacKey = make([]byte, masterMacKeySize)
	m.Version = masterDefaultVersion

	if _, err = rand.Read(m.EncryptKey); err != nil {
		return
	}

	_, err = rand.Read(m.MacKey)

	return
}

func calcVersionMac(m *masterKey, em *encryptedMasterKey) []byte {
	hash := hmac.New(sha256.New, m.MacKey)
	var verBytes [4]byte
	binary.BigEndian.PutUint32(verBytes[:], em.Version)
	_, err := hash.Write(verBytes[:])
	if err != nil {
		panic(err)
	}
	return hash.Sum(nil)
}

func scryptPassphrase(encKey *encryptedMasterKey, passphrase string) ([]byte, error) {
	// Since vault version 6, the password is NFC normalized.
	passphrase = norm.NFC.String(passphrase)

	return scrypt.Key([]byte(passphrase), encKey.ScryptSalt, encKey.ScryptCostParam, encKey.ScryptBlockSize, 1, masterEncryptKeySize)
}

// marshal encrypts the MasterKey with a passphrase and writes it.
func (m masterKey) marshal(w io.Writer, passphrase string) (err error) {
	encKey := encryptedMasterKey{
		Version:         m.Version,
		ScryptCostParam: masterDefaultScryptCostParam,
		ScryptBlockSize: masterDefaultScryptBlockSize,
	}

	encKey.ScryptSalt = make([]byte, masterDefaultScryptSaltSize)
	if _, err = rand.Read(encKey.ScryptSalt); err != nil {
		return
	}

	kek, err := scryptPassphrase(&encKey, passphrase)
	if err != nil {
		return
	}

	cipher, err := aes.NewCipher(kek)
	if err != nil {
		return
	}

	if encKey.PrimaryMasterKey, err = aeswrap.Wrap(cipher, m.EncryptKey); err != nil {
		return
	}
	if encKey.HmacMasterKey, err = aeswrap.Wrap(cipher, m.MacKey); err != nil {
		return
	}

	encKey.VersionMac = calcVersionMac(&m, &encKey)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	err = enc.Encode(encKey)

	return
}

// unmarshalMasterKey reads the master key and decrypts it with a passphrase.
func unmarshalMasterKey(r io.Reader, passphrase string) (m masterKey, err error) {
	encKey := &encryptedMasterKey{}

	if err = json.NewDecoder(r).Decode(encKey); err != nil {
		err = fmt.Errorf("failed to parse master key json: %w", err)
		return
	}

	if encKey.ScryptCostParam > maxScryptCostParam ||
		encKey.ScryptBlockSize > maxScryptBlockSize ||
		128*encKey.ScryptCostParam*encKey.ScryptBlockSize > maxScryptWorkingMemory {
		err = fmt.Errorf("master key scrypt parameters exceed limits")
		return
	}

	kek, err := scryptPassphrase(encKey, passphrase)
	if err != nil {
		return
	}

	cipher, err := aes.NewCipher(kek)
	if err != nil {
		return
	}

	if m.EncryptKey, err = aeswrap.Unwrap(cipher, encKey.PrimaryMasterKey); err != nil {
		err = fmt.Errorf("failed to unwrap primary key: %w", err)
		return
	}
	if m.MacKey, err = aeswrap.Unwrap(cipher, encKey.HmacMasterKey); err != nil {
		err = fmt.Errorf("failed to unwrap hmac key: %w", err)
		return
	}

	if !hmac.Equal(encKey.VersionMac, calcVersionMac(&m, encKey)) {
		err = fmt.Errorf("failed to validate version hmac")
		return
	}
	m.Version = encKey.Version

	return
}
