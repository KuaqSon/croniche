// Package secret encrypts stored secret values and masks them in log output.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const keySize = 32

// Box seals and opens values with AES-256-GCM; the nonce is prepended to the ciphertext.
type Box struct{ aead cipher.AEAD }

// OpenBox loads the key at keyPath. With create, a missing key file is
// generated (mode 0600); without it, a missing file is an error. A key file that
// group or others can access is refused.
func OpenBox(keyPath string, create bool) (*Box, error) {
	key, err := readKey(keyPath)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, keySize)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		err = createKey(keyPath, key)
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

func readKey(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is accessible by group or others (mode %04o): chmod it to 0600", path, st.Mode().Perm())
	}
	return io.ReadAll(f)
}

// createKey writes a new key file and syncs it and its directory, so a crash
// cannot lose the key of secrets stored later. On failure no file is left behind.
func createKey(path string, key []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(path)
		}
	}()
	_, err = f.Write(key)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (b *Box) Seal(plain []byte) []byte { return b.aead.Seal(nil, nil, plain, nil) }

func (b *Box) Open(sealed []byte) ([]byte, error) { return b.aead.Open(nil, nil, sealed, nil) }
