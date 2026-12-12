// Package totp implements TOTP (RFC 6238) multi-factor authentication for
// CapScope. It mirrors DockNest's sign-in flow: password + authenticator app
// code, with recovery codes for account recovery.
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"time"
)

const (
	// Issuer is the TOTP issuer name embedded in the QR code URI.
	Issuer = "CapScope"
	// CodeDigits is the number of digits in a TOTP code (RFC 6238 default 6).
	CodeDigits = 6
	// Interval is the TOTP time step in seconds (RFC 6238 default 30).
	Interval = 30
	// RecoveryCodeCount is how many recovery codes are generated at enrolment.
	RecoveryCodeCount = 10
	// RecoveryCodeLength is the length of each recovery code in characters.
	RecoveryCodeLength = 8
)

// Secret is a TOTP secret key plus enrolment metadata.
type Secret struct {
	// Key is the base32-encoded secret key shared between CapScope and the
	// authenticator app.
	Key string `json:"key"`
	// URI is the otpauth:// URL for QR code scanning.
	URI string `json:"uri"`
	// RecoveryCodeHashes are hex-encoded SHA-256 hashes of recovery codes.
	// The plaintext codes are shown to the user once at enrolment and never
	// stored again.
	RecoveryCodeHashes []string `json:"recovery_code_hashes"`
	// Enabled is true after the user has verified their first TOTP code.
	Enabled bool `json:"enabled"`
}

// GenerateSecret creates a new TOTP secret for a user.
func GenerateSecret(username string) (*Secret, error) {
	// 160-bit secret (20 bytes), base32-encoded -> 32 chars.
	keyBytes := make([]byte, 20)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	key := base32.StdEncoding.EncodeToString(keyBytes)
	uri := fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&digits=%d&period=%d",
		Issuer, username, key, Issuer, CodeDigits, Interval)
	// Generate recovery codes.
	var recoveryCodeHashes []string
	for i := 0; i < RecoveryCodeCount; i++ {
		code, err := recoveryCode()
		if err != nil {
			return nil, err
		}
		hash := sha256Hex(code)
		recoveryCodeHashes = append(recoveryCodeHashes, hash)
		// Store plaintext code temporarily in the secret for enrolment flow.
		_ = code
	}
	return &Secret{
		Key:                 key,
		URI:                 uri,
		RecoveryCodeHashes:  recoveryCodeHashes,
	}, nil
}

// VerifyCode validates a 6-digit TOTP code against the secret, allowing a
// ±1 time-step clock skew tolerance.
func VerifyCode(key, code string) bool {
	secret, err := base32.StdEncoding.DecodeString(strings.ToUpper(key))
	if err != nil {
		return false
	}
	now := time.Now().Unix()
	for offset := -1; offset <= 1; offset++ {
		t := (now + int64(offset)*Interval) / Interval
		if computeHOTP(secret, t) == code {
			return true
		}
	}
	return false
}

// VerifyRecoveryCode checks a recovery code against the stored hashes.
// Returns true if the code matches one of the hashes. The matched hash is
// removed from the returned slice so it can't be reused.
func VerifyRecoveryCode(code string, hashes []string) (bool, []string) {
	hash := sha256Hex(code)
	for i, h := range hashes {
		if h == hash {
			newHashes := make([]string, 0, len(hashes)-1)
			newHashes = append(newHashes, hashes[:i]...)
			newHashes = append(newHashes, hashes[i+1:]...)
			return true, newHashes
		}
	}
	return false, hashes
}

// computeHOTP computes the HMAC-based OTP for a given counter value.
func computeHOTP(secret []byte, counter int64) string {
	counterBytes := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		counterBytes[i] = byte(counter >> uint8((7-i)*8))
	}
	mac := hmac.New(sha1.New, secret)
	mac.Write(counterBytes)
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	bin := ((uint32(sum[offset]) & 0x7f) << 24) |
		((uint32(sum[offset+1]) & 0xff) << 16) |
		((uint32(sum[offset+2]) & 0xff) << 8) |
		(uint32(sum[offset+3]) & 0xff)
	otp := bin % 1000000
	return strconv.FormatUint(uint64(otp), 10)
}

// sha256Hex returns the hex SHA-256 of a string.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// recoveryCode generates a random alphanumeric recovery code.
func recoveryCode() (string, error) {
	const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, RecoveryCodeLength)
	for i := range b {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			return "", err
		}
		b[i] = chars[idx.Int64()]
	}
	return string(b), nil
}

// RecoveryCodePlaintext is returned alongside Secret at enrolment: the
// plaintext recovery codes (shown once, never stored).
type RecoveryCodePlaintext struct {
	Codes []string `json:"codes"`
}

// GenerateSecretWithCodes creates a TOTP secret and returns both the Secret
// (for storage) and the plaintext recovery codes (for one-time display).
func GenerateSecretWithCodes(username string) (*Secret, *RecoveryCodePlaintext, error) {
	keyBytes := make([]byte, 20)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, nil, err
	}
	key := base32.StdEncoding.EncodeToString(keyBytes)
	uri := fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&digits=%d&period=%d",
		Issuer, username, key, Issuer, CodeDigits, Interval)
	var plaintextCodes []string
	var hashes []string
	for i := 0; i < RecoveryCodeCount; i++ {
		code, err := recoveryCode()
		if err != nil {
			return nil, nil, err
		}
		plaintextCodes = append(plaintextCodes, code)
		hashes = append(hashes, sha256Hex(code))
	}
	return &Secret{
		Key:                 key,
		URI:                 uri,
		RecoveryCodeHashes:  hashes,
	}, &RecoveryCodePlaintext{Codes: plaintextCodes}, nil
}

// MarshalJSON omits the recovery code hashes from JSON output (they are
// sensitive and only needed internally).
func (s *Secret) MarshalJSON() ([]byte, error) {
	type alias Secret
	return json.Marshal(&struct {
		*alias
		RecoveryCodeHashes []string `json:"-"`
	}{
		alias:             (*alias)(s),
		RecoveryCodeHashes: nil,
	})
}

// Ensure imports are used.
var _ = slog.New
var _ = errors.New
