package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	minUsernameLen = 3
	maxUsernameLen = 32
	minPasswordLen = 8
	maxPasswordLen = 128

	maxArgonMemoryKiB = 1024 * 1024 // 1 GiB cap against crafted hash DoS
	maxArgonTime      = 20
	maxArgonThreads   = 16
	minSaltBytes      = 8
	maxSaltBytes      = 64
	minKeyBytes       = 16
	maxKeyBytes       = 128
)

var (
	// ErrInvalidUsername indicates username length or character constraints failed.
	ErrInvalidUsername = errors.New("username must be 3-32 characters of letters, digits, '_' or '-'")
	// ErrInvalidPassword indicates password length or UTF-8 validation failed.
	ErrInvalidPassword = errors.New("password must be 8-128 valid UTF-8 bytes")
	// ErrInvalidHashFormat indicates a stored password hash is malformed or uses unsupported parameters.
	ErrInvalidHashFormat = errors.New("invalid password hash format")

	usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,32}$`)
)

// Argon2Params configures Argon2id key derivation parameters.
type Argon2Params struct {
	Memory      uint32
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

// DefaultArgon2Params returns balanced production Argon2id parameters (64 MiB, t=2, p=2).
func DefaultArgon2Params() Argon2Params {
	return Argon2Params{
		Memory:      64 * 1024,
		Iterations:  2,
		Parallelism: 2,
		SaltLength:  16,
		KeyLength:   32,
	}
}

// ValidateUsername verifies username matches schema constraints (3-32 chars, [a-zA-Z0-9_-]).
func ValidateUsername(username string) error {
	if len(username) < minUsernameLen || len(username) > maxUsernameLen || !usernameRe.MatchString(username) {
		return ErrInvalidUsername
	}
	return nil
}

// ValidatePassword enforces valid UTF-8 and bounded byte length (8-128 bytes).
func ValidatePassword(password string) error {
	if !utf8.ValidString(password) || len(password) < minPasswordLen || len(password) > maxPasswordLen {
		return ErrInvalidPassword
	}
	return nil
}

// HashPassword hashes password with DefaultArgon2Params and a random cryptographic salt.
func HashPassword(password string) (string, error) {
	return HashPasswordWithParams(password, DefaultArgon2Params())
}

// HashPasswordWithParams validates password and returns a PHC-formatted Argon2id hash string.
func HashPasswordWithParams(password string, params Argon2Params) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	if err := validateArgonParams(params); err != nil {
		return "", err
	}

	salt := make([]byte, params.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}

	hash := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, params.KeyLength)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, params.Memory, params.Iterations, params.Parallelism, b64Salt, b64Hash), nil
}

// VerifyPassword checks plaintext password against a PHC-formatted Argon2id hash in constant time.
func VerifyPassword(password, encodedHash string) (bool, error) {
	if len(password) == 0 || len(password) > maxPasswordLen || !utf8.ValidString(password) {
		return false, nil
	}

	params, salt, expectedHash, err := decodeArgonHash(encodedHash)
	if err != nil {
		return false, err
	}

	actualHash := argon2.IDKey([]byte(password), salt, params.Iterations, params.Memory, params.Parallelism, uint32(len(expectedHash)))
	return subtle.ConstantTimeCompare(actualHash, expectedHash) == 1, nil
}

func validateArgonParams(p Argon2Params) error {
	if p.Memory == 0 || p.Memory > maxArgonMemoryKiB {
		return fmt.Errorf("%w: invalid memory parameter", ErrInvalidHashFormat)
	}
	if p.Iterations == 0 || p.Iterations > maxArgonTime {
		return fmt.Errorf("%w: invalid iterations parameter", ErrInvalidHashFormat)
	}
	if p.Parallelism == 0 || p.Parallelism > maxArgonThreads {
		return fmt.Errorf("%w: invalid parallelism parameter", ErrInvalidHashFormat)
	}
	if p.SaltLength < minSaltBytes || p.SaltLength > maxSaltBytes {
		return fmt.Errorf("%w: invalid salt length", ErrInvalidHashFormat)
	}
	if p.KeyLength < minKeyBytes || p.KeyLength > maxKeyBytes {
		return fmt.Errorf("%w: invalid key length", ErrInvalidHashFormat)
	}
	return nil
}

func decodeArgonHash(encoded string) (Argon2Params, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return Argon2Params{}, nil, nil, ErrInvalidHashFormat
	}

	versionPart := strings.TrimPrefix(parts[2], "v=")
	if versionPart == parts[2] {
		return Argon2Params{}, nil, nil, ErrInvalidHashFormat
	}
	version, err := strconv.Atoi(versionPart)
	if err != nil || version != argon2.Version {
		return Argon2Params{}, nil, nil, ErrInvalidHashFormat
	}

	params, err := parseParamTriplet(parts[3])
	if err != nil {
		return Argon2Params{}, nil, nil, err
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return Argon2Params{}, nil, nil, ErrInvalidHashFormat
	}
	hash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return Argon2Params{}, nil, nil, ErrInvalidHashFormat
	}

	params.SaltLength = uint32(len(salt))
	params.KeyLength = uint32(len(hash))
	if err := validateArgonParams(params); err != nil {
		return Argon2Params{}, nil, nil, err
	}

	return params, salt, hash, nil
}

func parseParamTriplet(raw string) (Argon2Params, error) {
	fields := strings.Split(raw, ",")
	if len(fields) != 3 {
		return Argon2Params{}, ErrInvalidHashFormat
	}

	var p Argon2Params
	for i, prefix := range []string{"m=", "t=", "p="} {
		valStr := strings.TrimPrefix(fields[i], prefix)
		if valStr == fields[i] {
			return Argon2Params{}, ErrInvalidHashFormat
		}
		val, err := strconv.ParseUint(valStr, 10, 32)
		if err != nil {
			return Argon2Params{}, ErrInvalidHashFormat
		}
		switch i {
		case 0:
			p.Memory = uint32(val)
		case 1:
			p.Iterations = uint32(val)
		case 2:
			if val > 255 {
				return Argon2Params{}, ErrInvalidHashFormat
			}
			p.Parallelism = uint8(val)
		}
	}
	return p, nil
}
