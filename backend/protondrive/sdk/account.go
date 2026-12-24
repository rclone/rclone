//go:build (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)) || (darwin && (amd64 || arm64)) || (freebsd && (386 || amd64 || arm || arm64)) || ((netbsd || openbsd) && amd64)

package sdk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/ProtonMail/gopenpgp/v3/crypto"
	"github.com/rclone/rclone/fs"
)

type accountKey struct {
	ID         string
	PrivateKey string
	Token      string
	Signature  string
}

type address struct {
	ID    string
	Email string
	Keys  []accountKey
}

// account provides the keys of the user and of others to the SDK.
type account struct {
	session *session
	pgp     *openPGP

	addresses []unlockedAddress

	mu         sync.Mutex
	publicKeys map[string][]*sharedKey // of others by email
}

type unlockedAddress struct {
	id    string
	email string
	keys  []unlockedKey
}

type unlockedKey struct {
	id  string
	key *sharedKey
}

func newAccount(s *session, pgp *openPGP) *account {
	return &account{session: s, pgp: pgp, publicKeys: map[string][]*sharedKey{}}
}

// unlock fetches and unlocks the keys of the user
func (a *account) unlock(ctx context.Context) error {
	user, err := a.session.user(ctx, a.session.do)
	if err != nil {
		return err
	}
	addresses, err := a.session.addresses(ctx)
	if err != nil {
		return err
	}
	password, err := base64.StdEncoding.DecodeString(a.session.credentials().SaltedKeyPass)
	if err != nil {
		return err
	}
	userKeys, err := crypto.NewKeyRing(nil)
	if err != nil {
		return err
	}
	for _, k := range user.Keys {
		key, err := crypto.NewPrivateKeyFromArmored(k.PrivateKey, password)
		if err == nil {
			err = userKeys.AddKey(key)
		}
		if err != nil {
			// Keys from before a password reset stay locked
			fs.Debugf(nil, "Can't unlock Proton user key %s: %v", k.ID, err)
		}
	}
	if userKeys.CountEntities() == 0 {
		return errors.New("failed to unlock the user keys")
	}
	a.addresses = nil
	for _, addr := range addresses {
		unlocked := unlockedAddress{id: addr.ID, email: addr.Email}
		for _, k := range addr.Keys {
			key, err := a.unlockAddressKey(k, userKeys, password)
			if err != nil {
				fs.Debugf(nil, "Can't unlock Proton address key %s: %v", k.ID, err)
				continue
			}
			unlocked.keys = append(unlocked.keys, unlockedKey{id: k.ID, key: &sharedKey{original: key}})
		}
		if len(unlocked.keys) > 0 {
			a.addresses = append(a.addresses, unlocked)
		}
	}
	if len(a.addresses) == 0 {
		return errors.New("failed to unlock the keys of any address")
	}
	return nil
}

func (a *account) unlockAddressKey(k accountKey, userKeys *crypto.KeyRing, password []byte) (*crypto.Key, error) {
	if k.Token != "" {
		req := &cryptoRequest{ArmoredMessage: k.Token, ArmoredSignature: k.Signature}
		message, err := req.message(nil)
		if err != nil {
			return nil, err
		}
		signature, err := req.signature(nil)
		if err != nil {
			return nil, err
		}
		decryption, err := a.pgp.standard.Decryption().DecryptionKeys(userKeys).New()
		if err != nil {
			return nil, err
		}
		token, err := decryption.Decrypt(message, crypto.Bytes)
		if err != nil {
			return nil, err
		}
		verified, err := a.pgp.verify(req, userKeys, token.Bytes(), signature)
		if err != nil {
			return nil, err
		}
		if err := verified.SignatureError(); err != nil {
			return nil, err
		}
		password = token.Bytes()
	}
	return crypto.NewPrivateKeyFromArmored(k.PrivateKey, password)
}

func (a *account) ops() map[string]asyncOp {
	return map[string]asyncOp{
		"addresses":  a.addressesOp,
		"publicKeys": a.publicKeysOp,
	}
}

func (a *account) addressesOp(context.Context, []byte, buffers, *buffers) (any, error) {
	type jsKey struct {
		ID  string `json:"id"`
		Key int    `json:"key"`
	}
	type jsAddress struct {
		Email           string  `json:"email"`
		AddressID       string  `json:"addressId"`
		PrimaryKeyIndex int     `json:"primaryKeyIndex"`
		Keys            []jsKey `json:"keys"`
	}
	var result []jsAddress
	for _, addr := range a.addresses {
		js := jsAddress{Email: addr.email, AddressID: addr.id}
		for _, k := range addr.keys {
			js.Keys = append(js.Keys, jsKey{ID: k.id, Key: a.pgp.keys.add(k.key)})
		}
		result = append(result, js)
	}
	return result, nil
}

func (a *account) publicKeysOp(ctx context.Context, request []byte, _ buffers, _ *buffers) (any, error) {
	var req struct {
		Email   string
		Refresh bool
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	keys, err := a.lookup(ctx, req.Email, req.Refresh)
	if err != nil {
		return nil, fmt.Errorf("failed to get public keys: %w", err)
	}
	ids := make([]int, len(keys))
	for i, key := range keys {
		ids[i] = a.pgp.keys.add(key)
	}
	return ids, nil
}

func (a *account) lookup(ctx context.Context, email string, refresh bool) ([]*sharedKey, error) {
	for _, addr := range a.addresses {
		if strings.EqualFold(addr.email, email) {
			keys := make([]*sharedKey, len(addr.keys))
			for i, k := range addr.keys {
				keys[i] = k.key
			}
			return keys, nil
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if keys, ok := a.publicKeys[email]; ok && !refresh {
		return keys, nil
	}
	armored, err := a.session.publicKeys(ctx, email)
	if err != nil {
		return nil, err
	}
	keys := make([]*sharedKey, len(armored))
	for i := range armored {
		key, err := crypto.NewKeyFromArmored(armored[i])
		if err != nil {
			return nil, err
		}
		keys[i] = &sharedKey{original: key}
	}
	a.publicKeys[email] = keys
	return keys, nil
}
