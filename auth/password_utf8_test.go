package auth

import "testing"

func TestHashPasswordRejectsInvalidUTF8(t *testing.T) {
	if hash, err := HashPassword([]byte{'a', 0xff, 'b'}); err == nil || hash != "" {
		t.Fatal("invalid UTF-8 password must not produce a hash")
	}
	password := []byte("\u5bc6\u78bc🔐")
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, password) {
		t.Fatal("valid Unicode password must verify")
	}
}
