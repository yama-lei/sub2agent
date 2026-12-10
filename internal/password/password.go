// Package password hashes and checks portal passwords with argon2id
// (RFC 9106), stored in the PHC string form
// $argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>.
//
// Hashing takes about 19 MiB of memory, so at most a few run at once: a
// burst of sign-ins waits rather than running the server out of memory.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// The OWASP minimum for argon2id: 19 MiB, 2 passes, 1 lane.
const (
	memoryKiB = 19 * 1024
	passes    = 2
	lanes     = 1
	saltLen   = 16
	keyLen    = 32
)

// MinLen and MaxLen bound a new password, in characters (NIST SP 800-63B:
// at least 8, no composition rules; the cap keeps hashing bounded).
const (
	MinLen = 8
	MaxLen = 128
)

// ErrMismatch is a password that doesn't match the hash.
var ErrMismatch = errors.New("password: mismatch")

var slots = make(chan struct{}, 4)

var b64 = base64.RawStdEncoding

// Check says why a new password can't be used, or nil.
func Check(pw string) error {
	n := utf8.RuneCountInString(pw)
	switch {
	case n < MinLen:
		return fmt.Errorf("a password has at least %d characters", MinLen)
	case n > MaxLen:
		return fmt.Errorf("a password has at most %d characters", MaxLen)
	}
	return nil
}

// Hash returns the PHC string for pw.
func Hash(pw string) (string, error) {
	if err := Check(pw); err != nil {
		return "", err
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := derive(pw, salt, memoryKiB, passes, lanes, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, memoryKiB, passes, lanes,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// Verify checks pw against a PHC string from Hash. An empty or malformed
// hash never matches.
func Verify(pw, encoded string) error {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return ErrMismatch
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil ||
		m < 8*1024 || m > 256*1024 || t < 1 || t > 10 || p < 1 || p > 8 {
		return ErrMismatch
	}
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(want) < 16 || len(want) > 64 || len(pw) > 4*MaxLen {
		return ErrMismatch
	}
	if subtle.ConstantTimeCompare(derive(pw, salt, m, t, p, uint32(len(want))), want) != 1 {
		return ErrMismatch
	}
	return nil
}

// dummy is checked against when there is no user, so a wrong email takes
// as long as a wrong password and doesn't tell which emails exist.
var dummy, _ = Hash("not-a-real-password")

// Waste spends the time a Verify would.
func Waste(pw string) { _ = Verify(pw, dummy) }

func derive(pw string, salt []byte, m, t uint32, p uint8, n uint32) []byte {
	slots <- struct{}{}
	defer func() { <-slots }()
	return argon2.IDKey([]byte(pw), salt, t, m, p, n)
}

// Generate makes a random password: 16 characters from an alphabet
// without look-alikes (about 92 bits).
func Generate() (string, error) {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	limit := 256 - 256%len(alphabet) // bytes at or past it would skew the draw
	out := make([]byte, 0, 16)
	b := make([]byte, 32)
	for len(out) < cap(out) {
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		for _, c := range b {
			if int(c) < limit && len(out) < cap(out) {
				out = append(out, alphabet[int(c)%len(alphabet)])
			}
		}
	}
	return string(out), nil
}

// DeriveKey derives a 32-byte encryption key from pw and salt with the
// hashing parameters. The salt must differ from the one in pw's stored
// hash, or that hash would give the key away.
func DeriveKey(pw string, salt []byte) []byte {
	return derive(pw, salt, memoryKiB, passes, lanes, 32)
}
