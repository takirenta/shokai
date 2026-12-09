package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestHashAndVerify(t *testing.T) {
	const pw = "correct-horse-12"
	hash, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	// PHC format with the OWASP-minimum Argon2id parameters the
	// package documents (m=19456 KiB, t=2, p=1).
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("hash format = %q, want $argon2id$v=19$m=19456,t=2,p=1$ prefix", hash)
	}
	ok, err := VerifyPassword(pw, hash)
	if err != nil {
		t.Fatalf("VerifyPassword: %v", err)
	}
	if !ok {
		t.Error("VerifyPassword(correct) = false, want true")
	}
	ok, err = VerifyPassword("wrong-password-99", hash)
	if err != nil {
		t.Fatalf("VerifyPassword(wrong): %v", err)
	}
	if ok {
		t.Error("VerifyPassword(wrong) = true, want false")
	}
}

func TestHashUsesRandomSalt(t *testing.T) {
	const pw = "same-password-12"
	h1, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	h2, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if h1 == h2 {
		t.Error("two hashes of the same password are identical; salt is not random")
	}
}

func TestVerifyInvalidHash(t *testing.T) {
	for _, bad := range []string{
		"",
		"not-a-hash",
		"$argon2id$v=19$m=19456,t=2,p=1$!!!$%%%",
		"$bcrypt$v=19$m=19456,t=2,p=1$AAAA$BBBB",
	} {
		ok, err := VerifyPassword("whatever-12345", bad)
		if ok {
			t.Errorf("VerifyPassword(_, %q) = true, want false", bad)
		}
		if !errors.Is(err, ErrInvalidHash) {
			t.Errorf("VerifyPassword(_, %q) error = %v, want ErrInvalidHash", bad, err)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	tests := []struct {
		name     string
		password string
		loginID  string
		old      string
		wantErr  bool
	}{
		{"valid", "a-very-fine-password", "user@example.jp", "", false},
		{"exactly minimum length", "123456789012", "user@example.jp", "", false},
		{"too short", "12345678901", "user@example.jp", "", true},
		{"japanese counts as runes: 11 chars", "あいうえおかきくけこさ", "user@example.jp", "", true},
		{"japanese counts as runes: 12 chars", "あいうえおかきくけこさし", "user@example.jp", "", false},
		{"equal to login ID", "user@example.jp", "user@example.jp", "", true},
		{"equal to current password", "current-password", "user@example.jp", "current-password", true},
		{"empty old password skips old check", "current-password", "user@example.jp", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePassword(tt.password, tt.loginID, tt.old)
			if tt.wantErr && err == nil {
				t.Errorf("ValidatePassword(%q) = nil, want error", tt.password)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("ValidatePassword(%q) = %v, want nil", tt.password, err)
			}
		})
	}
}
