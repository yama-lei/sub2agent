// Package crypto provides AES-256-GCM encryption at rest for upstream account
// credentials/proxy URLs and SHA-256 hashing for API keys.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const KeySize = 32

// HashAPIKey returns the lowercase hex SHA-256 digest of a raw API key.
func HashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// GenerateAPIKey generates a cryptographically random API key with prefix "sub_k_"
// and returns (rawKey, displayPrefix, sha256Hex).
func GenerateAPIKey() (raw, prefix, hash string, err error) {
	var buf [24]byte
	if _, err = rand.Read(buf[:]); err != nil {
		return "", "", "", err
	}
	raw = "sub_k_" + base64.RawURLEncoding.EncodeToString(buf[:])
	prefix = raw[:14]
	hash = HashAPIKey(raw)
	return raw, prefix, hash, nil
}

// RandomHex returns n random bytes encoded as lowercase hex.
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Box encrypts and decrypts secrets using AES-256-GCM.
type Box struct {
	aead cipher.AEAD
}

// NewBox creates a Box from a 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("crypto: master key must be %d bytes, got %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// LoadOrCreateMasterKey loads a 32-byte hex/base64 master key from envVar if set,
// else reads keyFile, creating it with mode 0600 if it does not exist.
func LoadOrCreateMasterKey(envVar, keyFile string) (*Box, error) {
	if envVar != "" {
		if raw := strings.TrimSpace(os.Getenv(envVar)); raw != "" {
			key, err := decodeKey(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", envVar, err)
			}
			return NewBox(key)
		}
	}
	if keyFile == "" {
		return nil, errors.New("crypto: master key env and keyfile are both empty")
	}
	if b, err := os.ReadFile(keyFile); err == nil {
		key, err := decodeKey(strings.TrimSpace(string(b)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", keyFile, err)
		}
		return NewBox(key)
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return NewBox(key)
}

func decodeKey(s string) ([]byte, error) {
	if len(s) == KeySize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	return nil, fmt.Errorf("expected 32-byte hex or base64 key")
}

// Seal encrypts plaintext with a random nonce, returning nonce||ciphertext.
func (b *Box) Seal(plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 {
		return nil, nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open decrypts a nonce||ciphertext payload produced by Seal.
func (b *Box) Open(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) == 0 {
		return nil, nil
	}
	ns := b.aead.NonceSize()
	if len(ciphertext) < ns {
		return nil, errors.New("crypto: ciphertext too short")
	}
	return b.aead.Open(nil, ciphertext[:ns], ciphertext[ns:], nil)
}

// SealWith encrypts plaintext bound to aad: Open fails unless OpenWith is
// given the same aad. It returns nonce||ciphertext.
func (b *Box) SealWith(plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, plaintext, aad), nil
}

// OpenWith decrypts a SealWith payload sealed with aad.
func (b *Box) OpenWith(ciphertext, aad []byte) ([]byte, error) {
	ns := b.aead.NonceSize()
	if len(ciphertext) < ns+b.aead.Overhead() {
		return nil, errors.New("crypto: ciphertext too short")
	}
	return b.aead.Open(nil, ciphertext[:ns], ciphertext[ns:], aad)
}
