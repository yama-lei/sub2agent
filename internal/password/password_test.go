package password

import (
	"strings"
	"testing"
)

func TestHashVerifiesOnlyItsOwnPassword(t *testing.T) {
	h, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") || strings.Contains(h, "correct") {
		t.Fatalf("hash = %q", h)
	}
	if err := Verify("correct horse battery", h); err != nil {
		t.Fatal(err)
	}
	if Verify("correct horse batterz", h) == nil {
		t.Fatal("wrong password matched")
	}
	h2, _ := Hash("correct horse battery")
	if h2 == h {
		t.Fatal("two hashes of one password are equal: no salt")
	}
}

// A hash that isn't one Hash made (empty for users without a password,
// or tampered with in the database) never matches, and can't make the
// server spend unbounded memory.
func TestMalformedOrCostlyHashNeverMatches(t *testing.T) {
	h, _ := Hash("password123")
	for _, bad := range []string{
		"",
		"password123",
		strings.Replace(h, "argon2id", "argon2i", 1),
		strings.Replace(h, "m=19456", "m=4194304", 1),
		strings.Replace(h, "t=2", "t=1000", 1),
		h[:len(h)-10],
	} {
		if Verify("password123", bad) == nil {
			t.Fatalf("matched %q", bad)
		}
	}
}

func TestNewPasswordLength(t *testing.T) {
	if Check("short") == nil || Check(strings.Repeat("x", MaxLen+1)) == nil {
		t.Fatal("bad length accepted")
	}
	if _, err := Hash("short"); err == nil {
		t.Fatal("hashed a short password")
	}
	if Check("eight888") != nil || Check("密码密码密码密码") != nil {
		t.Fatal("good password refused")
	}
}

func TestGeneratedPasswordsAreUsable(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		p, err := Generate()
		if err != nil || len(p) != 16 || Check(p) != nil || seen[p] {
			t.Fatalf("generated %q, %v", p, err)
		}
		seen[p] = true
	}
}
