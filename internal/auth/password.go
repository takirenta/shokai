// Package auth holds Shokai's password hashing and password policy.
//
// Passwords are hashed with Argon2id (architecture doc §5.2). The
// encoded form is the PHC string format:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<base64 salt>$<base64 hash>
//
// Parameters follow the OWASP cheat sheet minimum for Argon2id
// (m=19 MiB, t=2, p=1). Plaintext passwords are never stored.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters (OWASP minimum recommendation).
const (
	argonTime    = 2
	argonMemory  = 19 * 1024 // KiB = 19 MiB
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

// ErrInvalidHash is returned when a stored hash cannot be parsed.
var ErrInvalidHash = errors.New("invalid password hash format")

// HashPassword returns the PHC-encoded Argon2id hash of password,
// with a fresh random salt.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash)), nil
}

// VerifyPassword reports whether password matches the PHC-encoded
// hash produced by HashPassword. The comparison is constant-time.
func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	// ["", "argon2id", "v=19", "m=...,t=...,p=...", salt, hash]
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, ErrInvalidHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return false, ErrInvalidHash
	}
	var mem, time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &time, &threads); err != nil {
		return false, ErrInvalidHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, ErrInvalidHash
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, ErrInvalidHash
	}
	got := argon2.IDKey([]byte(password), salt, time, mem, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// MinPasswordLength is the default password policy floor
// (architecture doc §5.2: 12 characters or more by default).
const MinPasswordLength = 12

// ValidatePassword checks password against the default policy:
// at least MinPasswordLength characters, not equal to the login ID,
// and not equal to the current password (when old is given).
// It returns a Japanese message suitable for showing to the user.
func ValidatePassword(password, loginID, old string) error {
	if len([]rune(password)) < MinPasswordLength {
		return fmt.Errorf("パスワードは%d文字以上にしてください", MinPasswordLength)
	}
	if loginID != "" && password == loginID {
		return errors.New("パスワードにログインIDと同じ文字列は使えません")
	}
	if old != "" && password == old {
		return errors.New("現在のパスワードと同じパスワードは使えません")
	}
	return nil
}
