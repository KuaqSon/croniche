package service

import (
	"strings"
	"testing"
)

func TestPasswordHash(t *testing.T) {
	h1, err := hashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := hashPassword("correct horse battery")
	if !strings.HasPrefix(h1, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("hash prefix: %q", h1)
	}
	if h1 == h2 {
		t.Fatal("two hashes of one password are equal")
	}
	if ok, err := verifyPassword(h1, "correct horse battery"); !ok || err != nil {
		t.Fatalf("right password: %v, %v", ok, err)
	}
	if ok, err := verifyPassword(h1, "another horse battery"); ok || err != nil {
		t.Fatalf("wrong password: %v, %v", ok, err)
	}
	for _, bad := range []string{"", "x", "$argon2id$v=19$m=0,t=2,p=1$AAAA$AAAA", "$argon2id$v=19$m=19456,t=0,p=1$AAAA$AAAA",
		"$argon2id$v=19$m=19456,t=2,p=0$AAAA$AAAA", "$argon2id$v=19$m=19456,t=2,p=1$!!$AAAA", "$argon2id$v=19$m=19456,t=2,p=1$AAAA$",
		"$argon2i$v=19$m=19456,t=2,p=1$AAAA$AAAA", "$argon2id$v=18$m=19456,t=2,p=1$AAAA$AAAA",
		"$argon2id$v=19$m=4294967295,t=2,p=1$AAAA$AAAA"} {
		if ok, err := verifyPassword(bad, "whatever password"); ok || err == nil {
			t.Errorf("hash %q: ok=%v err=%v, want an error", bad, ok, err)
		}
	}
}
