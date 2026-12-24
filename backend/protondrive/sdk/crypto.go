//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package sdk

import (
	"bytes"
	"context"
	stdcrypto "crypto"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/ProtonMail/go-crypto/openpgp/s2k"
	"github.com/ProtonMail/gopenpgp/v3/armor"
	"github.com/ProtonMail/gopenpgp/v3/constants"
	"github.com/ProtonMail/gopenpgp/v3/crypto"
	"github.com/ProtonMail/gopenpgp/v3/profile"
)

// verificationOffset is how far in the future a signature may be, to allow
// for differences between clocks. It is what Proton's own clients use.
const verificationOffset = time.Minute

// These are the values of VERIFICATION_STATUS in @protontech/crypto
const (
	statusNotSigned = iota
	statusValid
	statusInvalid
)

// openPGP implements the cryptographic operations used by the SDK.
type openPGP struct {
	keys registry[*sharedKey]
	// aead makes keys that ask for AEAD, and uses AEAD for the recipients
	// that ask for it. standard never does.
	aead, standard *crypto.PGPHandle
	clockOffset    atomic.Int64 // server time minus local time
}

// sharedKey is a key for concurrent use. The library keeps the results of
// checks in its keys without locking, so every operation gets its own copy.
type sharedKey struct {
	original *crypto.Key

	mu   sync.Mutex
	idle []*crypto.Key // copies not in use
}

func (k *sharedKey) acquire() (*crypto.Key, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n := len(k.idle); n > 0 {
		key := k.idle[n-1]
		k.idle = k.idle[:n-1]
		return key, nil
	}
	return k.original.Copy()
}

func (k *sharedKey) release(key *crypto.Key) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.idle = append(k.idle, key)
}

func newOpenPGP() *openPGP {
	newHandle := func(aead *packet.AEADConfig) *crypto.PGPHandle {
		p := profile.Default()
		p.AeadEncryption = aead
		// The passphrases of node keys are random so don't need to be made
		// expensive to guess. Proton's clients use this count too.
		p.S2kKeyEncryption = &s2k.Config{S2KMode: s2k.IteratedSaltedS2K, Hash: stdcrypto.SHA256, S2KCount: 65536}
		// Accounts can have old or imported keys, which Proton accepts
		p.AllowAllPublicKeyAlgorithms = true
		p.InsecureAllowWeakRSA = true
		p.InsecureAllowDecryptionWithSigningKeys = true
		return crypto.PGPWithProfile(p)
	}
	return &openPGP{
		aead:     newHandle(&packet.AEADConfig{DefaultMode: packet.AEADModeGCM}),
		standard: newHandle(nil),
	}
}

// setServerTime uses the clock of the server from now on, as signatures from
// the future aren't accepted.
func (p *openPGP) setServerTime(t time.Time) {
	p.clockOffset.Store(int64(time.Until(t)))
}

func (p *openPGP) now() int64 {
	return time.Now().Add(time.Duration(p.clockOffset.Load())).Unix()
}

func (p *openPGP) verifyTime() int64 {
	return p.now() + int64(verificationOffset/time.Second)
}

// cryptoRequest is the union of the options passed to CryptoProxy
type cryptoRequest struct {
	EncryptionKeys   []int
	DecryptionKeys   []int
	SigningKeys      []int
	VerificationKeys []int
	SessionKeys      []sessionKey
	SessionKey       *sessionKey
	sessionKey       // for encryptSessionKey
	Passwords        []string
	Key              int
	Passphrase       string
	Name             string

	BinaryData       *ref
	BinaryMessage    *ref
	BinarySignature  *ref
	ArmoredKey       string
	ArmoredMessage   string
	ArmoredSignature string

	Format           string
	Detached         bool
	Compress         bool
	SignatureContext *struct {
		Value    string
		Critical bool
		Required bool
	}
	Config struct {
		AeadProtect              bool
		IgnoreSEIPDv2FeatureFlag bool
	}

	release []func() // to call when done
}

type sessionKey struct {
	Data          *ref    `json:"data"`
	Algorithm     *string `json:"algorithm"`
	AeadAlgorithm string  `json:"aeadAlgorithm,omitempty"`
}

func (k *sessionKey) decode(in buffers) *crypto.SessionKey {
	algorithm := constants.AES256
	if k.Algorithm != nil {
		algorithm = *k.Algorithm
	}
	return crypto.NewSessionKeyFromTokenWithAead(in.get(k.Data), algorithm, k.AeadAlgorithm != "")
}

func encodeSessionKey(sk *crypto.SessionKey, out *buffers) sessionKey {
	k := sessionKey{Data: out.add(sk.Key)}
	if sk.Algo != "" {
		k.Algorithm = &sk.Algo
	}
	if sk.IsV6() && sk.Algo != "" {
		k.AeadAlgorithm = "gcm"
	}
	return k
}

type verifyResult struct {
	Data   *ref     `json:"data,omitempty"`
	Status int      `json:"verificationStatus"`
	Errors []string `json:"errors,omitempty"`
}

func (r *verifyResult) set(result *crypto.VerifyResult) {
	err := result.SignatureErrorExplicit()
	switch {
	case err == nil:
		r.Status = statusValid
	case err.Status == constants.SIGNATURE_NOT_SIGNED:
		r.Status = statusNotSigned
	default:
		r.Status = statusInvalid
		r.Errors = []string{err.Error()}
	}
}

// ops returns the operations by the name of the CryptoProxy method
func (p *openPGP) ops() map[string]asyncOp {
	ops := map[string]asyncOp{}
	for name, op := range map[string]func(req *cryptoRequest, in buffers, out *buffers) (any, error){
		"generateSessionKey": p.generateSessionKey,
		"encryptSessionKey":  p.encryptSessionKey,
		"decryptSessionKey":  p.decryptSessionKey,
		"generateKey":        p.generateKey,
		"exportPrivateKey":   p.exportPrivateKey,
		"importPrivateKey":   p.importPrivateKey,
		"encryptMessage":     p.encryptMessage,
		"decryptMessage":     p.decryptMessage,
		"signMessage":        p.signMessage,
		"verifyMessage":      p.verifyMessage,
	} {
		ops[name] = func(_ context.Context, request []byte, in buffers, out *buffers) (any, error) {
			var req cryptoRequest
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, err
			}
			defer func() {
				for _, release := range req.release {
					release()
				}
			}()
			return op(&req, in, out)
		}
	}
	return ops
}

// keyRing returns copies of keys, which are for req until it is done
func (p *openPGP) keyRing(req *cryptoRequest, ids []int) (*crypto.KeyRing, error) {
	kr, err := crypto.NewKeyRing(nil)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		shared, err := p.keys.get(id)
		if err != nil {
			return nil, err
		}
		key, err := shared.acquire()
		if err != nil {
			return nil, err
		}
		req.release = append(req.release, func() { shared.release(key) })
		if err := kr.AddKey(key); err != nil {
			return nil, err
		}
	}
	return kr, nil
}

func (p *openPGP) newSessionKey(recipients *crypto.KeyRing, req *cryptoRequest) (*crypto.SessionKey, error) {
	handle := p.aead
	if req.Config.IgnoreSEIPDv2FeatureFlag {
		handle = p.standard
	}
	encryption, err := handle.Encryption().Recipients(recipients).EncryptionTime(p.now()).New()
	if err != nil {
		return nil, err
	}
	return encryption.GenerateSessionKey()
}

func (p *openPGP) generateSessionKey(req *cryptoRequest, _ buffers, out *buffers) (any, error) {
	recipients, err := p.keyRing(req, req.EncryptionKeys)
	if err != nil {
		return nil, err
	}
	sk, err := p.newSessionKey(recipients, req)
	if err != nil {
		return nil, err
	}
	return encodeSessionKey(sk, out), nil
}

func (p *openPGP) encryptKeyPacket(sk *crypto.SessionKey, recipients *crypto.KeyRing) ([]byte, error) {
	handle := p.standard
	if sk.IsV6() {
		handle = p.aead
	}
	encryption, err := handle.Encryption().Recipients(recipients).EncryptionTime(p.now()).New()
	if err != nil {
		return nil, err
	}
	return encryption.EncryptSessionKey(sk)
}

func (p *openPGP) encryptSessionKey(req *cryptoRequest, in buffers, out *buffers) (any, error) {
	sk := req.decode(in)
	if len(req.Passwords) == 1 {
		encryption, err := p.standard.Encryption().Password([]byte(req.Passwords[0])).New()
		if err != nil {
			return nil, err
		}
		keyPacket, err := encryption.EncryptSessionKey(sk)
		if err != nil {
			return nil, err
		}
		return out.add(keyPacket), nil
	}
	recipients, err := p.keyRing(req, req.EncryptionKeys)
	if err != nil {
		return nil, err
	}
	keyPacket, err := p.encryptKeyPacket(sk, recipients)
	if err != nil {
		return nil, err
	}
	return out.add(keyPacket), nil
}

// message returns the binary form of the message in req
func (req *cryptoRequest) message(in buffers) ([]byte, error) {
	if req.ArmoredMessage != "" {
		return armor.Unarmor(req.ArmoredMessage)
	}
	return in.get(req.BinaryMessage), nil
}

// signature returns the binary form of the signature in req, or nil
func (req *cryptoRequest) signature(in buffers) ([]byte, error) {
	if req.ArmoredSignature != "" {
		return armor.Unarmor(req.ArmoredSignature)
	}
	return in.get(req.BinarySignature), nil
}

func (p *openPGP) decryptSessionKey(req *cryptoRequest, in buffers, out *buffers) (any, error) {
	message, err := req.message(in)
	if err != nil {
		return nil, err
	}
	keys, err := p.keyRing(req, req.DecryptionKeys)
	if err != nil {
		return nil, err
	}
	decryption, err := p.standard.Decryption().DecryptionKeys(keys).New()
	if err != nil {
		return nil, err
	}
	sk, err := decryption.DecryptSessionKey(message)
	if err != nil {
		return nil, err
	}
	return encodeSessionKey(sk, out), nil
}

func (p *openPGP) generateKey(req *cryptoRequest, _ buffers, _ *buffers) (any, error) {
	handle := p.standard
	if req.Config.AeadProtect {
		handle = p.aead
	}
	key, err := handle.KeyGeneration().AddUserId(req.Name, "").GenerationTime(p.now()).New().GenerateKey()
	if err != nil {
		return nil, err
	}
	return p.keys.add(&sharedKey{original: key}), nil
}

func (p *openPGP) exportPrivateKey(req *cryptoRequest, _ buffers, _ *buffers) (any, error) {
	shared, err := p.keys.get(req.Key)
	if err != nil {
		return nil, err
	}
	key, err := shared.acquire()
	if err != nil {
		return nil, err
	}
	defer shared.release(key)
	locked, err := p.standard.LockKey(key, []byte(req.Passphrase))
	if err != nil {
		return nil, err
	}
	return locked.Armor()
}

func (p *openPGP) importPrivateKey(req *cryptoRequest, _ buffers, _ *buffers) (any, error) {
	key, err := crypto.NewPrivateKeyFromArmored(req.ArmoredKey, []byte(req.Passphrase))
	if err != nil {
		return nil, err
	}
	return p.keys.add(&sharedKey{original: key}), nil
}

type encryptResult struct {
	Message   any `json:"message"`
	Signature any `json:"signature,omitempty"`
}

func (p *openPGP) encryptMessage(req *cryptoRequest, in buffers, out *buffers) (any, error) {
	data := in.get(req.BinaryData)
	recipients, err := p.keyRing(req, req.EncryptionKeys)
	if err != nil {
		return nil, err
	}
	var sk *crypto.SessionKey
	if req.SessionKey != nil {
		sk = req.SessionKey.decode(in)
	} else {
		sk, err = p.newSessionKey(recipients, req)
		if err != nil {
			return nil, err
		}
	}

	builder := p.aead.Encryption().SessionKey(sk).SignTime(p.now())
	if req.Compress {
		builder = builder.Compress()
	}
	var result encryptResult
	if len(req.SigningKeys) > 0 {
		signingKeys, err := p.keyRing(req, req.SigningKeys)
		if err != nil {
			return nil, err
		}
		if req.Detached {
			result.Signature, err = p.sign(req, signingKeys, data, out)
			if err != nil {
				return nil, err
			}
		} else {
			builder = builder.SigningKeys(signingKeys)
		}
	}
	encryption, err := builder.New()
	if err != nil {
		return nil, err
	}
	encrypted, err := encryption.Encrypt(data)
	if err != nil {
		return nil, err
	}
	message := encrypted.Bytes()
	if len(req.EncryptionKeys) > 0 {
		keyPacket, err := p.encryptKeyPacket(sk, recipients)
		if err != nil {
			return nil, err
		}
		message = append(keyPacket, message...)
	}
	if req.Format == "binary" {
		result.Message = out.add(message)
	} else {
		result.Message, err = armor.ArmorWithType(message, constants.PGPMessageHeader)
	}
	return result, err
}

// sign makes a detached signature in the format of req
func (p *openPGP) sign(req *cryptoRequest, keys *crypto.KeyRing, data []byte, out *buffers) (any, error) {
	builder := p.standard.Sign().SigningKeys(keys).SignTime(p.now()).Detached()
	if req.SignatureContext != nil {
		builder = builder.SigningContext(crypto.NewSigningContext(req.SignatureContext.Value, req.SignatureContext.Critical))
	}
	signer, err := builder.New()
	if err != nil {
		return nil, err
	}
	if req.Format == "binary" {
		signature, err := signer.Sign(data, crypto.Bytes)
		if err != nil {
			return nil, err
		}
		return out.add(signature), nil
	}
	signature, err := signer.Sign(data, crypto.Armor)
	return string(signature), err
}

func (p *openPGP) signMessage(req *cryptoRequest, in buffers, out *buffers) (any, error) {
	if !req.Detached {
		return nil, errors.New("only detached signatures are supported")
	}
	keys, err := p.keyRing(req, req.SigningKeys)
	if err != nil {
		return nil, err
	}
	return p.sign(req, keys, in.get(req.BinaryData), out)
}

func (p *openPGP) verify(req *cryptoRequest, keys *crypto.KeyRing, data, signature []byte) (*crypto.VerifyResult, error) {
	builder := p.standard.Verify().VerificationKeys(keys).VerifyTime(p.verifyTime())
	if req.SignatureContext != nil {
		builder = builder.VerificationContext(
			crypto.NewVerificationContext(req.SignatureContext.Value, req.SignatureContext.Required, 0))
	}
	verifier, err := builder.New()
	if err != nil {
		return nil, err
	}
	return verifier.VerifyDetached(data, signature, crypto.Bytes)
}

func (p *openPGP) verifyMessage(req *cryptoRequest, in buffers, _ *buffers) (any, error) {
	keys, err := p.keyRing(req, req.VerificationKeys)
	if err != nil {
		return nil, err
	}
	signature, err := req.signature(in)
	if err != nil {
		return nil, err
	}
	verified, err := p.verify(req, keys, in.get(req.BinaryData), signature)
	if err != nil {
		return nil, err
	}
	var result verifyResult
	result.set(verified)
	return result, nil
}

func (p *openPGP) decryptMessage(req *cryptoRequest, in buffers, out *buffers) (any, error) {
	message, err := req.message(in)
	if err != nil {
		return nil, err
	}
	signature, err := req.signature(in)
	if err != nil {
		return nil, err
	}
	verificationKeys, err := p.keyRing(req, req.VerificationKeys)
	if err != nil {
		return nil, err
	}
	data, verified, err := p.decrypt(req, in, message, signature, verificationKeys)
	if err != nil {
		return nil, err
	}
	var result verifyResult
	result.set(verified)
	result.Data = out.add(data)
	return result, nil
}

func (p *openPGP) decrypt(req *cryptoRequest, in buffers, message, signature []byte, verificationKeys *crypto.KeyRing) ([]byte, *crypto.VerifyResult, error) {
	builder := p.standard.Decryption().
		VerificationKeys(verificationKeys).
		VerifyTime(p.verifyTime()).
		DisableIntendedRecipients()
	switch {
	case len(req.SessionKeys) > 0:
		keys := make([]*crypto.SessionKey, len(req.SessionKeys))
		for i := range keys {
			keys[i] = req.SessionKeys[i].decode(in)
		}
		builder = builder.SessionKeys(keys)
	case len(req.Passwords) > 0:
		builder = builder.Password([]byte(req.Passwords[0]))
	default:
		keys, err := p.keyRing(req, req.DecryptionKeys)
		if err != nil {
			return nil, nil, err
		}
		builder = builder.DecryptionKeys(keys)
	}
	decryption, err := builder.New()
	if err != nil {
		return nil, nil, err
	}
	reader, err := decryption.DecryptingReader(bytes.NewReader(message), crypto.Bytes)
	if err != nil {
		return nil, nil, err
	}
	// Decrypting adds little to the size, so this avoids growing the buffer
	buf := bytes.NewBuffer(make([]byte, 0, len(message)+bytes.MinRead))
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, nil, err
	}
	if signature != nil {
		verified, err := p.verify(req, verificationKeys, buf.Bytes(), signature)
		return buf.Bytes(), verified, err
	}
	verified, err := reader.VerifySignature()
	return buf.Bytes(), verified, err
}
