// Package secrets implements envelope encryption for credentials stored in the database.
//
// A 256-bit key-encryption key (KEK) is obtained either from a key file (Docker secret)
// or derived from an operator passphrase with Argon2id. Every secret is sealed with
// XChaCha20-Poly1305 using a random 192-bit nonce. The additional authenticated data
// binds each ciphertext to its storage location (table|column|row), so ciphertexts
// cannot be swapped between rows or columns without detection.
package secrets

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	formatV1 = 0x01
	keyLen   = chacha20poly1305.KeySize
	kcvAAD   = "blobfish|meta|kcv"
	kcvPlain = "blobfish-key-check-v1"
)

var (
	// ErrLocked is returned when the KEK has not been loaded yet (passphrase mode).
	ErrLocked = errors.New("secret store is locked")
	// ErrWrongKey is returned when the provided key does not match the stored key check value.
	ErrWrongKey = errors.New("master key does not match this installation")
	// ErrCorrupt is returned when a ciphertext fails authentication.
	ErrCorrupt = errors.New("secret ciphertext failed authentication")
)

// KDFParams are the Argon2id parameters used for passphrase mode.
type KDFParams struct {
	Salt    []byte `json:"salt"`
	Time    uint32 `json:"t"`
	Memory  uint32 `json:"m"` // KiB
	Threads uint8  `json:"p"`
}

// DefaultKDFParams returns recommended Argon2id parameters (RFC 9106 second recommendation, hardened).
func DefaultKDFParams() (KDFParams, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return KDFParams{}, err
	}
	return KDFParams{Salt: salt, Time: 3, Memory: 64 * 1024, Threads: 4}, nil
}

// DeriveKey derives a KEK from a passphrase.
func DeriveKey(passphrase string, p KDFParams) []byte {
	return argon2.IDKey([]byte(passphrase), p.Salt, p.Time, p.Memory, p.Threads, keyLen)
}

// LoadKeyFile reads a 32-byte key from a file. Accepted encodings: raw 32 bytes,
// 64 hex characters or standard/url base64 of 32 bytes.
func LoadKeyFile(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("master key file %s does not exist – create it with: docker compose run --rm blobfish key init: %w", path, err)
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("master key file %s is not accessible inside the container (%w). This happens with bind-mounted host files under SELinux, rootless Docker/userns-remap or Docker Desktop. Recommended: keep the key in the blobfish-key volume (docker compose run --rm -T blobfish key import < master.key)", path, err)
		}
		return nil, fmt.Errorf("master key file: %w", err)
	}
	if st.Mode().Perm()&0o007 != 0 {
		return nil, fmt.Errorf("master key file %s is world-accessible (mode %v); restrict it to 0400/0440", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path) //nolint:gosec // key file configured by the operator
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("master key file %s is not readable by root in the container (%w). Use the blobfish-key volume (docker compose run --rm -T blobfish key import < master.key) or, for a host file, make it owned by root with mode 0400; under SELinux, rootless Docker or Docker Desktop host files often stay inaccessible", path, err)
		}
		return nil, fmt.Errorf("master key file: %w", err)
	}
	return ParseKey(raw)
}

// ParseKey decodes a key in one of the accepted encodings.
func ParseKey(raw []byte) ([]byte, error) {
	if len(raw) == keyLen {
		return append([]byte(nil), raw...), nil
	}
	s := strings.TrimSpace(string(raw))
	if b, err := hex.DecodeString(s); err == nil && len(b) == keyLen {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == keyLen {
			return b, nil
		}
	}
	return nil, errors.New("master key must be 32 bytes (raw, 64 hex chars or base64)")
}

// GenerateKey returns a new random key encoded as hex.
func GenerateKey() (string, error) {
	k := make([]byte, keyLen)
	if _, err := rand.Read(k); err != nil {
		return "", err
	}
	return hex.EncodeToString(k), nil
}

// Box seals and opens secrets with the KEK. It is safe for concurrent use.
type Box struct {
	mu  sync.RWMutex
	key []byte
}

// NewBox returns a locked box.
func NewBox() *Box { return &Box{} }

// Unlocked reports whether a key is loaded.
func (b *Box) Unlocked() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.key != nil
}

// SetKey loads the KEK after verifying it against the stored key check value.
// If kcv is empty (fresh installation) the key is accepted and a new KCV is returned.
func (b *Box) SetKey(key, kcv []byte) (newKCV []byte, err error) {
	if len(key) != keyLen {
		return nil, errors.New("invalid key length")
	}
	k := append([]byte(nil), key...)
	if len(kcv) > 0 {
		pt, err := open(k, kcvAAD, kcv)
		if err != nil || subtle.ConstantTimeCompare(pt, []byte(kcvPlain)) != 1 {
			wipe(k)
			return nil, ErrWrongKey
		}
	} else {
		newKCV, err = seal(k, kcvAAD, []byte(kcvPlain))
		if err != nil {
			wipe(k)
			return nil, err
		}
	}
	b.mu.Lock()
	if b.key != nil {
		wipe(b.key)
	}
	b.key = k
	b.mu.Unlock()
	return newKCV, nil
}

// Lock wipes the key from memory.
func (b *Box) Lock() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.key != nil {
		wipe(b.key)
		b.key = nil
	}
}

// AAD builds the additional authenticated data for a stored secret.
func AAD(table, column string, rowID int64) string {
	return fmt.Sprintf("blobfish|%s|%s|%d", table, column, rowID)
}

// Seal encrypts plaintext bound to aad.
func (b *Box) Seal(aad string, plaintext []byte) ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.key == nil {
		return nil, ErrLocked
	}
	return seal(b.key, aad, plaintext)
}

// Open decrypts a ciphertext produced by Seal with the same aad.
func (b *Box) Open(aad string, ciphertext []byte) ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.key == nil {
		return nil, ErrLocked
	}
	return open(b.key, aad, ciphertext)
}

// SealString is a convenience wrapper for string secrets.
func (b *Box) SealString(aad, s string) ([]byte, error) { return b.Seal(aad, []byte(s)) }

// OpenString is a convenience wrapper for string secrets.
func (b *Box) OpenString(aad string, ct []byte) (string, error) {
	pt, err := b.Open(aad, ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func seal(key []byte, aad string, pt []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 1+aead.NonceSize(), 1+aead.NonceSize()+len(pt)+aead.Overhead())
	out[0] = formatV1
	if _, err := rand.Read(out[1:]); err != nil {
		return nil, err
	}
	ad := append([]byte{formatV1}, aad...)
	return aead.Seal(out, out[1:1+aead.NonceSize()], pt, ad), nil //nolint:gosec // false positive: nonce comes from crypto/rand above
}

func open(key []byte, aad string, ct []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	if len(ct) < 1+aead.NonceSize()+aead.Overhead() || ct[0] != formatV1 {
		return nil, ErrCorrupt
	}
	ad := append([]byte{formatV1}, aad...)
	pt, err := aead.Open(nil, ct[1:1+aead.NonceSize()], ct[1+aead.NonceSize():], ad)
	if err != nil {
		return nil, ErrCorrupt
	}
	return pt, nil
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// WriteKeyFile stores a key (hex) at path, root-only (0400), refusing to overwrite.
func WriteKeyFile(path string, key []byte) error {
	if len(key) != keyLen {
		return errors.New("invalid key length")
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists – refusing to overwrite an existing master key", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400) //nolint:gosec // key file configured by the operator
	if err != nil {
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
