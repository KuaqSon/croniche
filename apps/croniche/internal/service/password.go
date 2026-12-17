package service

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonMemory  = 19456 // KiB
	argonTime    = 2
	argonThreads = 1
	argonSaltLen = 16
	argonKeyLen  = 32

	// Upper bounds for parameters read back from a stored hash, so a damaged
	// value cannot make verification allocate gigabytes or spin for minutes.
	maxArgonMemory  = 1 << 20
	maxArgonTime    = 64
	maxArgonThreads = 64
	maxArgonKeyLen  = 128
)

var argon2Key = argon2.IDKey // replaced in tests to count calls

var b64 = base64.RawStdEncoding

// hashPassword returns an argon2id hash in PHC string format.
func hashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2Key([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// verifyPassword checks pw against a hash made by hashPassword. It reads the
// parameters from the hash, so hashes made with older parameters keep working.
func verifyPassword(hash, pw string) (bool, error) {
	errBad := errors.New("malformed password hash")
	f := strings.Split(hash, "$")
	if len(f) != 6 || f[0] != "" || f[1] != "argon2id" {
		return false, errBad
	}
	var ver int
	var mem, t, p uint32
	if n, err := fmt.Sscanf(f[2], "v=%d", &ver); n != 1 || err != nil || ver != argon2.Version {
		return false, errBad
	}
	if n, err := fmt.Sscanf(f[3], "m=%d,t=%d,p=%d", &mem, &t, &p); n != 3 || err != nil {
		return false, errBad
	}
	if mem == 0 || mem > maxArgonMemory || t == 0 || t > maxArgonTime || p == 0 || p > maxArgonThreads {
		return false, errBad
	}
	salt, err := b64.DecodeString(f[4])
	if err != nil || len(salt) == 0 {
		return false, errBad
	}
	want, err := b64.DecodeString(f[5])
	if err != nil || len(want) == 0 || len(want) > maxArgonKeyLen {
		return false, errBad
	}
	got := argon2Key([]byte(pw), salt, t, mem, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
