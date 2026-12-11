package harbor0

// End-to-end encryption, the same format the harbor0 apps use
// (packages/api-client/src/e2ee.ts in https://github.com/anirban1809/harbor0-clients).
//
// Keys: the account has one random 32-byte master key, which the server keeps
// only wrapped (AES-256-GCM) by a key derived from the passphrase (Argon2id) or
// from the recovery key (HKDF). Subkeys come from the master key with HKDF: one
// wraps file keys, one encrypts names.
//
// Files (format H0E1): an 80-byte header, then the content in 4 MiB chunks,
// each AES-256-GCM with its own nonce (file prefix ‖ chunk index) and the
// header plus a last-chunk flag as associated data, so chunks can't be
// reordered, swapped between files or cut off. Every file version has its own
// random content key, wrapped in the header.
//
// Names: "h0e1." + base64url(iv ‖ ciphertext). The IV is an HMAC of the name,
// so a name always encrypts the same way and the server can look names up.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/rclone/rclone/backend/harbor0/api"
	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

const (
	namePrefix   = "h0e1."
	maxNameBytes = 255     // longest plaintext name, in UTF-8 bytes
	chunkSize    = 4 << 20 // plaintext bytes per chunk
	headerSize   = 80
	tagSize      = 16
	headSize     = 20 // magic, version, chunk size and nonce prefix: the chunks' associated data
)

var (
	magic        = []byte("H0E1")
	masterAAD    = []byte("harbor0/e2ee/v1/master")
	nameAAD      = []byte("harbor0/e2ee/v1/name")
	b64          = base64.RawURLEncoding
	encryptedRe  = regexp.MustCompile(`^h0e1\.[A-Za-z0-9_-]+$`)
	errWrongKey  = errors.New("the passphrase or recovery key doesn't match")
	errCorrupt   = errors.New("encrypted data is damaged or was changed")
	errNameLimit = fmt.Errorf("name is longer than the %d bytes an encrypted account allows", maxNameBytes)
)

// accountKeys are the keys an unlocked account works with.
type accountKeys struct {
	fileWrap cipher.AEAD // wraps each file version's content key
	nameEnc  cipher.AEAD // encrypts names
	nameMac  []byte      // HMAC key giving each name its IV
}

func newGCM(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // keys are always 32 bytes
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

func deriveKey(secret, salt []byte, info string, length int) []byte {
	key, err := hkdf.Key(sha256.New, secret, salt, info, length)
	if err != nil {
		panic(err)
	}
	return key
}

// newAccountKeys derives the working keys from the master key.
func newAccountKeys(master []byte) *accountKeys {
	names := deriveKey(master, nil, "harbor0/e2ee/v1/names", 64)
	return &accountKeys{
		fileWrap: newGCM(deriveKey(master, nil, "harbor0/e2ee/v1/file-keys", 32)),
		nameEnc:  newGCM(names[:32]),
		nameMac:  names[32:],
	}
}

// unwrapMaster opens the master key sealed by kek.
func unwrapMaster(kek []byte, iv, ciphertext string) ([]byte, error) {
	nonce, err1 := b64.DecodeString(iv)
	sealed, err2 := b64.DecodeString(ciphertext)
	if err1 != nil || err2 != nil || len(nonce) != 12 {
		return nil, errCorrupt
	}
	master, err := newGCM(kek).Open(nil, nonce, sealed, masterAAD)
	if err != nil {
		return nil, errWrongKey
	}
	if len(master) != 32 {
		return nil, errCorrupt
	}
	return master, nil
}

// unlockWithPassphrase unwraps the master key with the account's passphrase.
func unlockWithPassphrase(e *api.PassphraseEnvelope, passphrase string) ([]byte, error) {
	salt, err := b64.DecodeString(e.Salt)
	if err != nil || e.KDF != "argon2id" || e.Parallelism < 1 || e.Parallelism > 255 {
		return nil, errCorrupt
	}
	kek := argon2.IDKey([]byte(norm.NFKC.String(passphrase)), salt, uint32(e.Iterations), uint32(e.MemoryKiB), uint8(e.Parallelism), 32)
	return unwrapMaster(kek, e.IV, e.Ciphertext)
}

// crockford is the alphabet recovery keys are written in.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// parseRecoveryKey reads a typed recovery key, forgiving case, spaces, dashes
// and look-alike letters.
func parseRecoveryKey(typed string) ([]byte, error) {
	chars := strings.NewReplacer(" ", "", "-", "", "\t", "", "O", "0", "I", "1", "L", "1", "U", "V").Replace(strings.ToUpper(typed))
	if len(chars) != 32 {
		return nil, errors.New("a recovery key has 32 letters and digits")
	}
	out := make([]byte, 0, 20)
	var value, bits uint
	for _, c := range chars {
		i := strings.IndexRune(crockford, c)
		if i < 0 {
			return nil, fmt.Errorf("%q can't be in a recovery key", c)
		}
		value = value<<5 | uint(i)
		bits += 5
		if bits >= 8 {
			out = append(out, byte(value>>(bits-8)))
			bits -= 8
		}
	}
	return out, nil
}

// unlockWithRecovery unwraps the master key with the account's recovery key.
func unlockWithRecovery(e *api.RecoveryEnvelope, recoveryKey string) ([]byte, error) {
	secret, err := parseRecoveryKey(recoveryKey)
	if err != nil {
		return nil, err
	}
	salt, err := b64.DecodeString(e.Salt)
	if err != nil || e.KDF != "hkdf" {
		return nil, errCorrupt
	}
	return unwrapMaster(deriveKey(secret, salt, "harbor0/e2ee/v1/recovery", 32), e.IV, e.Ciphertext)
}

// isEncryptedName reports whether a name as stored is encrypted.
func isEncryptedName(name string) bool {
	return encryptedRe.MatchString(name)
}

// encryptName encrypts a name for the server.
func (k *accountKeys) encryptName(name string) (string, error) {
	plain := []byte(norm.NFC.String(name))
	if len(plain) > maxNameBytes {
		return "", errNameLimit
	}
	mac := hmac.New(sha256.New, k.nameMac)
	mac.Write(plain)
	iv := mac.Sum(nil)[:12]
	return namePrefix + b64.EncodeToString(k.nameEnc.Seal(iv, iv, plain, nameAAD)), nil
}

// decryptName decrypts a name from the server.
func (k *accountKeys) decryptName(token string) (string, error) {
	sealed, err := b64.DecodeString(strings.TrimPrefix(token, namePrefix))
	if err != nil || len(sealed) < 12+tagSize {
		return "", errCorrupt
	}
	plain, err := k.nameEnc.Open(nil, sealed[:12], sealed[12:], nameAAD)
	if err != nil || !utf8.Valid(plain) {
		return "", errCorrupt
	}
	return string(plain), nil
}

// chunkCount is the number of chunks a file of plain bytes is sealed in.
func chunkCount(plain int64) int64 {
	return max(1, (plain+chunkSize-1)/chunkSize)
}

// encryptedSize is the stored size of a file of plain bytes.
func encryptedSize(plain int64) int64 {
	return headerSize + plain + tagSize*chunkCount(plain)
}

// plainSize is the original size of a stored encrypted file.
func plainSize(stored int64) int64 {
	body := stored - headerSize
	if body < tagSize {
		return 0
	}
	return body - tagSize*((body+chunkSize+tagSize-1)/(chunkSize+tagSize))
}

// fileCipher is one file version's content key.
type fileCipher struct {
	header [headerSize]byte
	aead   cipher.AEAD
}

// newFileCipher makes a random key for a new version.
func (k *accountKeys) newFileCipher() (*fileCipher, error) {
	c := &fileCipher{}
	h := c.header[:]
	copy(h, magic)
	h[4] = 1
	binary.BigEndian.PutUint32(h[8:12], chunkSize)
	content := make([]byte, 32)
	if _, err := rand.Read(content); err != nil {
		return nil, err
	}
	if _, err := rand.Read(h[12:32]); err != nil { // nonce prefix and wrap IV
		return nil, err
	}
	k.fileWrap.Seal(h[32:32], h[20:32], content, h[:headSize])
	c.aead = newGCM(content)
	return c, nil
}

// openFileCipher reads the key from a stored file's header.
func (k *accountKeys) openFileCipher(header []byte) (*fileCipher, error) {
	if len(header) < headerSize || string(header[:4]) != string(magic) || header[4] != 1 {
		return nil, errors.New("file isn't encrypted the way harbor0 expects")
	}
	if n := binary.BigEndian.Uint32(header[8:12]); n != chunkSize {
		return nil, fmt.Errorf("file is encrypted in chunks of %d bytes, which this version of rclone can't read", n)
	}
	c := &fileCipher{}
	copy(c.header[:], header)
	content, err := k.fileWrap.Open(nil, c.header[20:32], c.header[32:headerSize], c.header[:headSize])
	if err != nil {
		return nil, errCorrupt
	}
	c.aead = newGCM(content)
	return c, nil
}

func (c *fileCipher) nonce(index int64) []byte {
	n := make([]byte, 12)
	copy(n, c.header[12:20])
	binary.BigEndian.PutUint32(n[8:], uint32(index))
	return n
}

func (c *fileCipher) aad(last bool) []byte {
	aad := make([]byte, headSize+1)
	copy(aad, c.header[:headSize])
	if last {
		aad[headSize] = 1
	}
	return aad
}

// encrypter reads a file's stored bytes: the header, then each chunk of in
// sealed in turn.
type encrypter struct {
	c     *fileCipher
	in    io.Reader
	final int64  // index of the last chunk
	index int64  // next chunk to seal
	plain []byte // buffer for one chunk
	out   []byte // sealed bytes not yet read
}

// encrypt returns the stored bytes of in, which must be size bytes long.
func (c *fileCipher) encrypt(in io.Reader, size int64) io.Reader {
	return &encrypter{c: c, in: in, final: chunkCount(size) - 1, out: c.header[:]}
}

func (e *encrypter) Read(p []byte) (int, error) {
	for len(e.out) == 0 {
		if e.index > e.final {
			return 0, io.EOF
		}
		if e.plain == nil {
			e.plain = make([]byte, chunkSize, chunkSize+tagSize)
		}
		n, err := io.ReadFull(e.in, e.plain)
		last := e.index == e.final
		switch {
		case err == io.ErrUnexpectedEOF || err == io.EOF:
			if !last {
				return 0, io.ErrUnexpectedEOF
			}
		case err != nil:
			return 0, err
		case last:
			// The last chunk must end the file: a full one may only be followed by EOF.
			var one [1]byte
			if m, _ := io.ReadFull(e.in, one[:]); m > 0 {
				return 0, errors.New("source is longer than its declared size")
			}
		}
		e.out = e.c.aead.Seal(e.plain[:0], e.c.nonce(e.index), e.plain[:n], e.c.aad(last))
		e.index++
	}
	n := copy(p, e.out)
	e.out = e.out[n:]
	return n, nil
}

// decrypter reads plaintext from stored chunks, starting at chunk index.
type decrypter struct {
	c      *fileCipher
	in     io.ReadCloser
	total  int64 // plaintext size of the whole file
	index  int64 // next chunk to open
	skip   int64 // plaintext bytes to drop from the first chunk
	remain int64 // plaintext bytes still to return
	buf    []byte
	out    []byte
}

// decrypt reads plaintext [offset, offset+limit) of a file of total plaintext
// bytes, from in holding its stored bytes starting at the chunk with offset.
func (c *fileCipher) decrypt(in io.ReadCloser, total, offset, limit int64) io.ReadCloser {
	return &decrypter{c: c, in: in, total: total, index: offset / chunkSize, skip: offset % chunkSize, remain: limit}
}

func (d *decrypter) Read(p []byte) (int, error) {
	if d.remain <= 0 {
		return 0, io.EOF
	}
	for len(d.out) == 0 {
		final := chunkCount(d.total) - 1
		if d.index > final {
			return 0, io.ErrUnexpectedEOF
		}
		length := min(chunkSize, d.total-d.index*chunkSize) + tagSize
		if d.buf == nil {
			d.buf = make([]byte, chunkSize+tagSize)
		}
		if _, err := io.ReadFull(d.in, d.buf[:length]); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		plain, err := d.c.aead.Open(d.buf[:0], d.c.nonce(d.index), d.buf[:length], d.c.aad(d.index == final))
		if err != nil {
			return 0, errCorrupt
		}
		d.index++
		d.out = plain[min(d.skip, int64(len(plain))):]
		d.skip = 0
	}
	n := copy(p, d.out[:min(int64(len(d.out)), d.remain)])
	d.out = d.out[n:]
	d.remain -= int64(n)
	return n, nil
}

func (d *decrypter) Close() error {
	return d.in.Close()
}

// storedRange is the stored byte range [start, end) holding plaintext
// [offset, offset+limit) of a file of total plaintext bytes.
func storedRange(total, offset, limit int64) (start, end int64) {
	first := offset / chunkSize
	last := max(first, (offset+limit+chunkSize-1)/chunkSize-1)
	start = headerSize + first*(chunkSize+tagSize)
	end = min(encryptedSize(total), headerSize+(last+1)*(chunkSize+tagSize))
	return start, end
}
