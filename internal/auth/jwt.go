package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	// DefaultAccessTokenTTL is the 7-day JWT lifetime used in minimal v0.1.0.
	DefaultAccessTokenTTL = 7 * 24 * time.Hour
	minJWTSecretBytes     = 32
	tokenIssuer           = "termix"
)

var (
	// ErrInvalidToken indicates a malformed, untrusted, or wrongly signed JWT.
	ErrInvalidToken = errors.New("invalid access token")
	// ErrExpiredToken indicates the JWT has expired.
	ErrExpiredToken = errors.New("access token expired")
)

// Claims represents validated identity claims extracted from a Termix JWT.
type Claims struct {
	UserID    uuid.UUID
	Username  string
	ExpiresAt time.Time
}

type jwtPayload struct {
	Username string `json:"username"`
	jwt.RegisteredClaims
}

// TokenManager issues and verifies HS256 JWT access tokens.
type TokenManager struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// NewTokenManager constructs a TokenManager with secret (>= 32 bytes) and token TTL.
func NewTokenManager(secret string, ttl time.Duration) (*TokenManager, error) {
	if len(secret) < minJWTSecretBytes {
		return nil, fmt.Errorf("jwt secret must be at least %d bytes", minJWTSecretBytes)
	}
	if ttl <= 0 {
		return nil, errors.New("token TTL must be positive")
	}
	return &TokenManager{
		secret: []byte(secret),
		ttl:    ttl,
		now:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// WithNow overrides the clock function used for issuing and verifying tokens (for testing).
func (m *TokenManager) WithNow(now func() time.Time) {
	if now != nil {
		m.now = now
	}
}

// TTLSeconds returns the configured access-token lifetime in whole seconds.
func (m *TokenManager) TTLSeconds() int64 {
	return int64(m.ttl.Seconds())
}

// IssueToken creates a signed HS256 JWT for userID and username.
func (m *TokenManager) IssueToken(userID uuid.UUID, username string) (string, time.Time, error) {
	if userID == uuid.Nil {
		return "", time.Time{}, errors.New("user ID is required")
	}
	if err := ValidateUsername(username); err != nil {
		return "", time.Time{}, err
	}

	now := m.now().UTC()
	exp := now.Add(m.ttl)
	claims := jwtPayload{
		Username: username,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(m.secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign token: %w", err)
	}
	return signed, exp, nil
}

// VerifyToken validates signature, issuer, expiration, and subject UUID on tokenStr.
func (m *TokenManager) VerifyToken(tokenStr string) (Claims, error) {
	if tokenStr == "" {
		return Claims{}, ErrInvalidToken
	}

	var parsed jwtPayload
	token, err := jwt.ParseWithClaims(
		tokenStr,
		&parsed,
		func(_ *jwt.Token) (any, error) { return m.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(tokenIssuer),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(m.now),
	)
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return Claims{}, ErrExpiredToken
		}
		return Claims{}, ErrInvalidToken
	}
	if !token.Valid || parsed.ExpiresAt == nil {
		return Claims{}, ErrInvalidToken
	}

	userID, err := uuid.Parse(parsed.Subject)
	if err != nil || userID == uuid.Nil || ValidateUsername(parsed.Username) != nil {
		return Claims{}, ErrInvalidToken
	}

	return Claims{
		UserID:    userID,
		Username:  parsed.Username,
		ExpiresAt: parsed.ExpiresAt.Time.UTC(),
	}, nil
}
