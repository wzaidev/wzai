// Package crypto provides AES-256-GCM encryption helpers and master key
// management for secrets stored by the accounts/sandbox subsystem.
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

// EnvSecretKey is the environment variable holding the master key.
const EnvSecretKey = "WZAI_SECRET_KEY"

// SecretKeyFileName is the key file created under the deploy data directory.
const SecretKeyFileName = "secret.key"

// CipherPrefix marks encrypted values stored in the database.
const CipherPrefix = "enc:v1:"

// Mask replaces a sensitive value for non-revealed API views.
const Mask = "********"

// Box encrypts and decrypts secrets with AES-256-GCM.
type Box struct {
	aead cipher.AEAD
}

// NewBox builds a Box from a 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secret key must be 32 bytes, got %d", len(key))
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

// ParseKey materialises a 32-byte key from a configured string. Accepted
// encodings: raw 32 bytes, base64 (standard or raw) decoding to 32 bytes, hex
// decoding to 32 bytes; any other non-empty value is hashed with SHA-256.
func ParseKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty secret key")
	}
	if len(raw) == 32 {
		return []byte(raw), nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(raw); err == nil && len(b) == 32 {
		return b, nil
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:], nil
}

// LoadKey resolves the master key: WZAI_SECRET_KEY wins; otherwise a key file
// under dir is loaded (or created with 0600 permissions on first use).
func LoadKey(dir string) ([]byte, error) {
	if env := strings.TrimSpace(os.Getenv(EnvSecretKey)); env != "" {
		return ParseKey(env)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("secret key directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create secret key dir: %w", err)
	}
	path := filepath.Join(dir, SecretKeyFileName)
	if data, err := os.ReadFile(path); err == nil {
		key, perr := ParseKey(string(data))
		if perr != nil {
			return nil, fmt.Errorf("invalid secret key file %s: %w", path, perr)
		}
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read secret key: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	encoded := base64.RawStdEncoding.EncodeToString(key) + "\n"
	// O_EXCL avoids clobbering a key generated concurrently by another process.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil, rerr
			}
			return ParseKey(string(data))
		}
		return nil, fmt.Errorf("create secret key: %w", err)
	}
	if _, err := f.WriteString(encoded); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return key, nil
}

// Encrypt returns "enc:v1:" + base64(nonce || ciphertext). Empty input yields
// an empty string so optional fields stay NULL-like.
func (b *Box) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if b == nil {
		return "", errors.New("crypto box is not configured")
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return CipherPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt. Empty input yields an empty string.
func (b *Box) Decrypt(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if b == nil {
		return "", errors.New("crypto box is not configured")
	}
	data := stored
	if strings.HasPrefix(stored, CipherPrefix) {
		data = strings.TrimPrefix(stored, CipherPrefix)
	}
	raw, err := base64.RawStdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("decode secret: %w", err)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plain), nil
}

// IsEncrypted reports whether a stored value carries the cipher prefix.
func IsEncrypted(s string) bool {
	return strings.HasPrefix(s, CipherPrefix)
}

// MaskSecret returns an empty string for empty input and Mask otherwise.
func MaskSecret(s string) string {
	if s == "" {
		return ""
	}
	return Mask
}
