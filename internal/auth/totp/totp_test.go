package totp

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

func TestVerifyCode(t *testing.T) {
	// Generate a secret, then compute a code at the current time step and verify it.
	s, err := GenerateSecret("testuser")
	if err != nil {
		t.Fatal(err)
	}
	// Compute HOTP at current time step. VerifyCode decodes the base32 key
	// internally, so we must do the same to compute the expected code.
	now := time.Now().Unix()
	counter := now / Interval
	secretBytes, err := decodeBase32Test(s.Key)
	if err != nil {
		t.Fatal(err)
	}
	code := computeHOTP(secretBytes, counter)
	if code == "" {
		t.Fatal("computeHOTP returned empty")
	}
	// VerifyCode should accept the code.
	if !VerifyCode(s.Key, code) {
		t.Errorf("VerifyCode(%q, %q) = false, want true", s.Key, code)
	}
	// Wrong code should fail.
	if VerifyCode(s.Key, "000000") {
		t.Errorf("VerifyCode(%q, %q) = true, want false", s.Key, "000000")
	}
}

func TestGenerateSecret(t *testing.T) {
	s, err := GenerateSecret("testuser")
	if err != nil {
		t.Fatal(err)
	}
	if s.Key == "" {
		t.Error("expected non-empty key")
	}
	if s.URI == "" {
		t.Error("expected non-empty URI")
	}
	if !strings.HasPrefix(s.URI, "otpauth://totp/") {
		t.Errorf("unexpected URI prefix: %s", s.URI)
	}
	if len(s.RecoveryCodeHashes) != RecoveryCodeCount {
		t.Errorf("expected %d recovery codes, got %d", RecoveryCodeCount, len(s.RecoveryCodeHashes))
	}
}

func TestVerifyRecoveryCode(t *testing.T) {
	secret := "test-code"
	hash := sha256Hex(secret)
	hashes := []string{hash, "otherhash"}
	ok, remaining := VerifyRecoveryCode(secret, hashes)
	if !ok {
		t.Error("expected recovery code to match")
	}
	if len(remaining) != 1 {
		t.Errorf("expected 1 remaining hash, got %d", len(remaining))
	}
	// Used code should not match again.
	ok2, _ := VerifyRecoveryCode(secret, remaining)
	if ok2 {
		t.Error("expected used recovery code to not match again")
	}
}

func TestRecoveryCodeReuse(t *testing.T) {
	code := "ABCDEFGH"
	hash1 := sha256Hex(code)
	hash2 := sha256Hex("different")
	hashes := []string{hash1, hash2}
	// First use succeeds.
	ok, remaining := VerifyRecoveryCode(code, hashes)
	if !ok {
		t.Error("first use should succeed")
	}
	if len(remaining) != 1 {
		t.Errorf("expected 1 hash remaining, got %d", len(remaining))
	}
	// Second use with same code should fail (hash was removed).
	ok2, remaining2 := VerifyRecoveryCode(code, remaining)
	if ok2 {
		t.Error("reused code should fail")
	}
	if len(remaining2) != 1 {
		t.Errorf("expected 1 hash remaining after failed reuse, got %d", len(remaining2))
	}
}

// decodeBase32Test decodes a base32 string (with or without padding).
func decodeBase32Test(s string) ([]byte, error) {
	return base32.StdEncoding.DecodeString(strings.ToUpper(s))
}
