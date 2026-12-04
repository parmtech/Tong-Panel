package auth

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

func TestPasswordHashRoundTrip(t *testing.T) {
	password := []byte("correct horse battery staple")
	encoded, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("unexpected PHC profile: %q", encoded)
	}
	if !VerifyPassword(password, encoded) {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword([]byte("incorrect password"), encoded) {
		t.Fatal("incorrect password accepted")
	}
	if VerifyPassword([]byte("short"), encoded) {
		t.Fatal("password below the configured minimum accepted")
	}
	if PasswordHashNeedsRehash(encoded) {
		t.Fatal("current profile requires rehash")
	}
}

func TestPasswordHashUsesIndependentSalts(t *testing.T) {
	first, err := HashPassword([]byte("long-enough-password"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := HashPassword([]byte("long-enough-password"))
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("same password received same encoded hash")
	}
}

func TestPasswordHashRejectsLengthBounds(t *testing.T) {
	if _, err := HashPassword([]byte("short")); err != ErrPasswordTooShort {
		t.Fatalf("short password error = %v", err)
	}
	if _, err := HashPassword([]byte(strings.Repeat("x", maxPasswordBytes+1))); err != ErrPasswordTooLong {
		t.Fatalf("oversized password error = %v", err)
	}
	valid := "$argon2id$v=19$m=65536,t=3,p=4$MDEyMzQ1Njc4OWFiY2RlZg$MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	if VerifyPassword([]byte(strings.Repeat("x", maxPasswordBytes+1)), valid) {
		t.Fatal("oversized password verified")
	}
}

// TestPasswordLengthBoundsAreBytesNotRunes (TP3 checklist 2.2) pins the
// exact 12/1024 boundaries and proves they are measured in bytes, not
// runes: a rune-counting implementation would fail the multi-byte cases
// below (11 runes / 22 bytes must pass the minimum; 513 runes / 1026
// bytes must fail the maximum).
func TestPasswordLengthBoundsAreBytesNotRunes(t *testing.T) {
	twoByte := "é"   // 2 bytes in UTF-8, 1 rune.
	threeByte := "€" // 3 bytes in UTF-8, 1 rune.
	cases := []struct {
		name     string
		password string
		wantErr  error
	}{
		{"exactly 12 ASCII bytes", strings.Repeat("x", 12), nil},
		{"exactly 1024 ASCII bytes", strings.Repeat("x", maxPasswordBytes), nil},
		{"11 ASCII bytes", strings.Repeat("x", 11), ErrPasswordTooShort},
		{"6 two-byte runes is 12 bytes", strings.Repeat(twoByte, 6), nil},
		{"4 three-byte runes is 12 bytes", strings.Repeat(threeByte, 4), nil},
		{"11 two-byte runes is 22 bytes", strings.Repeat(twoByte, 11), nil},
		{"512 two-byte runes is 1024 bytes", strings.Repeat(twoByte, 512), nil},
		{"513 two-byte runes is 1026 bytes", strings.Repeat(twoByte, 513), ErrPasswordTooLong},
		{"342 three-byte runes is 1026 bytes", strings.Repeat(threeByte, 342), ErrPasswordTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := HashPassword([]byte(tc.password))
			if err != tc.wantErr {
				t.Fatalf("HashPassword(%d bytes, %d runes) error = %v, want %v",
					len(tc.password), utf8.RuneCountInString(tc.password), err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if !VerifyPassword([]byte(tc.password), encoded) {
				t.Fatalf("multi-byte password (%d bytes, %d runes) did not verify against its own hash",
					len(tc.password), utf8.RuneCountInString(tc.password))
			}
		})
	}
	// Verification enforces the same byte bound, proven with hashes
	// computed directly (bypassing HashPassword's creation bound): a
	// 1026-byte multi-byte password must NOT verify even though its
	// hash matches, while a 1024-byte one must verify.
	salt := []byte("0123456789abcdef")
	encode := func(password []byte) string {
		hash := argon2.IDKey(password, salt, passwordHashTime, passwordHashMemoryKiB, passwordHashThreads, passwordHashLength)
		return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
			passwordHashMemoryKiB, passwordHashTime, passwordHashThreads,
			base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(hash))
	}
	over := []byte(strings.Repeat(twoByte, 513)) // 1026 bytes, 513 runes.
	if VerifyPassword(over, encode(over)) {
		t.Fatal("1026-byte multi-byte password verified despite matching hash")
	}
	atMax := []byte(strings.Repeat(twoByte, 512)) // 1024 bytes, 512 runes.
	if !VerifyPassword(atMax, encode(atMax)) {
		t.Fatal("1024-byte multi-byte password did not verify against its own hash")
	}
}

func TestPasswordVerifyAcceptsLegacyHashBelowCreationMinimum(t *testing.T) {
	password := []byte("short")
	salt := []byte("0123456789abcdef")
	hash := argon2.IDKey(password, salt, passwordHashTime, passwordHashMemoryKiB, passwordHashThreads, passwordHashLength)
	encoded := fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		passwordHashMemoryKiB, passwordHashTime, passwordHashThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(hash))
	if !VerifyPassword(password, encoded) {
		t.Fatal("valid legacy password below the current creation minimum was rejected")
	}
	if _, err := HashPassword(password); err != ErrPasswordTooShort {
		t.Fatalf("new short password error = %v", err)
	}
}

func TestPasswordPHCRejectsMalformedAndUnboundedParameters(t *testing.T) {
	validSalt := "MDEyMzQ1Njc4OWFiY2RlZg"
	validHash := "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	for _, encoded := range []string{
		"",
		"$argon2i$v=19$m=65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=16$m=65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=4294967295,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=131073,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,t=999999,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,t=7,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,t=3,p=255$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=+65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,m=65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,t=3,p=4,x=1$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=65536,t=3,p=4$short$" + validHash,
		"$argon2id$v=19$m=65536,t=3,p=4$" + validSalt + "$short",
		"$argon2id$v=19$m=65536,t=3,p=4$" + validSalt[:8] + "\n" + validSalt[8:] + "$" + validHash,
		"$argon2id$v=19$m=65536,t=3,p=4$" + validSalt + "$" + validHash[:8] + "\r\n" + validHash[8:],
	} {
		if VerifyPassword([]byte("irrelevant"), encoded) {
			t.Fatalf("accepted malformed PHC string %q", encoded)
		}
		if !PasswordHashNeedsRehash(encoded) {
			t.Fatalf("malformed PHC string does not require rehash: %q", encoded)
		}
	}
	if VerifyPassword([]byte("password"), strings.Repeat("x", maxPasswordPHCBytes+1)) {
		t.Fatal("oversized PHC string accepted")
	}
}

func TestPasswordPHCRehashBoundedAlternateProfile(t *testing.T) {
	encoded := "$argon2id$v=19$m=131072,t=4,p=2$MDEyMzQ1Njc4OWFiY2RlZg$MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	if !PasswordHashNeedsRehash(encoded) {
		t.Fatal("alternate bounded profile should be rehashed")
	}
	if passwordHashCanRehashWithoutDowngrade(encoded) {
		t.Fatal("automatic login rehash would downgrade a stronger stored profile")
	}
	weaker := "$argon2id$v=19$m=65536,t=3,p=2$MDEyMzQ1Njc4OWFiY2RlZg$MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	if !passwordHashCanRehashWithoutDowngrade(weaker) {
		t.Fatal("weaker supported profile should upgrade to current profile")
	}
}

func BenchmarkHashPassword(b *testing.B) {
	password := []byte("correct horse battery staple")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := HashPassword(password); err != nil {
			b.Fatal(err)
		}
	}
}

func FuzzParseArgon2PHC(f *testing.F) {
	validSalt := "MDEyMzQ1Njc4OWFiY2RlZg"
	validHash := "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	for _, seed := range []string{
		"",
		"$argon2id$v=19$m=65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2i$v=19$m=65536,t=3,p=4$" + validSalt + "$" + validHash,
		"$argon2id$v=19$m=+65536,t=3,p=4$" + validSalt + "$" + validHash,
		strings.Repeat("x", maxPasswordPHCBytes+1),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, encoded string) {
		_, _ = parseArgon2PHC(encoded)
	})
}
