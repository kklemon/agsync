package bundle

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

var (
	envelopeMagic = []byte("AGSE1") // agsync encrypted envelope v1

	ErrEncryptionKeyRequired = errors.New("session bundle is encrypted; configure an encryption key to decrypt")
	ErrDecryptFailed         = errors.New("failed to decrypt session bundle (wrong encryption key or corrupted data)")
)

const (
	saltSize  = 16
	nonceSize = 12
)

// IsEncrypted reports whether data begins with the agsync encryption envelope header.
func IsEncrypted(data []byte) bool {
	if len(data) < len(envelopeMagic) {
		return false
	}
	for i := range envelopeMagic {
		if data[i] != envelopeMagic[i] {
			return false
		}
	}
	return true
}

func deriveKey(passphrase string, salt []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(passphrase), salt, "agsync-bundle-aes256gcm-v1", 32)
}

// Encrypt wraps plaintext in an authenticated AES-256-GCM envelope.
// Layout: "AGSE1" (5) || salt (16) || nonce (12) || ciphertext+tag.
func Encrypt(plaintext []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, errors.New("encryption key must not be empty")
	}
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	key, err := deriveKey(passphrase, salt)
	if err != nil {
		return nil, fmt.Errorf("derive key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	header := make([]byte, 0, len(envelopeMagic)+saltSize+nonceSize)
	header = append(header, envelopeMagic...)
	header = append(header, salt...)
	header = append(header, nonce...)

	ciphertext := aead.Seal(nil, nonce, plaintext, header)
	out := make([]byte, 0, len(header)+len(ciphertext))
	out = append(out, header...)
	out = append(out, ciphertext...)
	return out, nil
}

// Decrypt authenticates and decrypts an AGSE1 envelope.
func Decrypt(data []byte, passphrase string) ([]byte, error) {
	if !IsEncrypted(data) {
		return data, nil
	}
	if passphrase == "" {
		return nil, ErrEncryptionKeyRequired
	}
	headerLen := len(envelopeMagic) + saltSize + nonceSize
	if len(data) <= headerLen {
		return nil, ErrDecryptFailed
	}
	header := data[:headerLen]
	salt := data[len(envelopeMagic) : len(envelopeMagic)+saltSize]
	nonce := data[len(envelopeMagic)+saltSize : headerLen]
	ciphertext := data[headerLen:]

	key, err := deriveKey(passphrase, salt)
	if err != nil {
		return nil, fmt.Errorf("derive key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext, header)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	return plaintext, nil
}
