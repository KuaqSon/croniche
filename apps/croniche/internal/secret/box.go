// Package secret encrypts stored secret values and masks them in log output.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
)

const keySize = 32

// Box seals and opens values with AES-256-GCM; the nonce is prepended to the ciphertext.
type Box struct{ aead cipher.AEAD }

// OpenBox loads the key at keyPath. With create, a missing key file is
// generated (mode 0600); without it, a missing file is an error.
func OpenBox(keyPath string, create bool) (*Box, error) {
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, keySize)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		var f *os.File
		if f, err = os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			_, err = f.Write(key)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("secret key: %w", err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("secret key %s: want %d bytes, got %d", keyPath, keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead}, nil
}

func (b *Box) Seal(plain []byte) []byte { return b.aead.Seal(nil, nil, plain, nil) }

func (b *Box) Open(sealed []byte) ([]byte, error) { return b.aead.Open(nil, nil, sealed, nil) }
