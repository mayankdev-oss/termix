package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/storage"
)

var fastTestParams = Argon2Params{
	Memory:      8 * 1024,
	Iterations:  1,
	Parallelism: 1,
	SaltLength:  16,
	KeyLength:   32,
}

func TestValidateUsernameAndPassword(t *testing.T) {
	for _, valid := range []string{"abc", "alice_01", "bob-99", strings.Repeat("x", 32)} {
		if err := ValidateUsername(valid); err != nil {
			t.Errorf("ValidateUsername(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "ab", strings.Repeat("x", 33), "alice smith", "alice!", "alice\n"} {
		if err := ValidateUsername(invalid); !errors.Is(err, ErrInvalidUsername) {
			t.Errorf("ValidateUsername(%q) = %v, want ErrInvalidUsername", invalid, err)
		}
	}

	if err := ValidatePassword("12345678"); err != nil {
		t.Errorf("valid 8-byte password failed: %v", err)
	}
	for _, invalid := range []string{"", "short", strings.Repeat("a", 129), string([]byte{0xff, 0xfe, 'a', 'b', 'c', 'd', 'e', 'f'})} {
		if err := ValidatePassword(invalid); !errors.Is(err, ErrInvalidPassword) {
			t.Errorf("ValidatePassword(%q) = %v, want ErrInvalidPassword", invalid, err)
		}
	}
}

func TestHashAndVerifyPassword(t *testing.T) {
	hash1, err := HashPasswordWithParams("correct-horse-battery", fastTestParams)
	if err != nil {
		t.Fatalf("hash1 error: %v", err)
	}
	hash2, err := HashPasswordWithParams("correct-horse-battery", fastTestParams)
	if err != nil {
		t.Fatalf("hash2 error: %v", err)
	}
	if hash1 == hash2 {
		t.Fatal("expected random salt to yield distinct hashes for identical passwords")
	}

	ok, err := VerifyPassword("correct-horse-battery", hash1)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = VerifyPassword("wrong-password", hash1)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong = (%v, %v), want (false, nil)", ok, err)
	}

	// Malformed / oversized / invalid hashes fail cleanly.
	for _, badHash := range []string{
		"",
		"$bcrypt$v=19$m=8192,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"$argon2id$v=99$m=8192,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"$argon2id$v=19$m=99999999,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2g",
		"$argon2id$v=19$m=8192,t=1,p=1$!!!$aGFzaGhhc2g",
	} {
		if _, err := VerifyPassword("correct-horse-battery", badHash); !errors.Is(err, ErrInvalidHashFormat) {
			t.Errorf("VerifyPassword(%q) error = %v, want ErrInvalidHashFormat", badHash, err)
		}
	}
}

func TestTokenManagerIssueAndVerify(t *testing.T) {
	if _, err := NewTokenManager("too-short", DefaultAccessTokenTTL); err == nil {
		t.Fatal("expected error for short JWT secret")
	}

	const secret = "0123456789abcdef0123456789abcdef"
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	tm, err := NewTokenManager(secret, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	tm.WithNow(func() time.Time { return now })

	userID := uuid.New()
	tok, exp, err := tm.IssueToken(userID, "alice")
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	if !exp.Equal(now.Add(7 * 24 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want +7d", exp)
	}

	claims, err := tm.VerifyToken(tok)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if claims.UserID != userID || claims.Username != "alice" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// Wrong secret rejected.
	otherTM, _ := NewTokenManager("fedcba9876543210fedcba9876543210", DefaultAccessTokenTTL)
	otherTM.WithNow(func() time.Time { return now })
	if _, err := otherTM.VerifyToken(tok); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("wrong secret err = %v, want ErrInvalidToken", err)
	}

	// Expired token rejected with ErrExpiredToken.
	tm.WithNow(func() time.Time { return now.Add(8 * 24 * time.Hour) })
	if _, err := tm.VerifyToken(tok); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("expired token err = %v, want ErrExpiredToken", err)
	}

	// Unsigned "alg=none" token rejected.
	noneTok, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwtPayload{
		Username: "alice",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   userID.String(),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	tm.WithNow(func() time.Time { return now })
	if _, err := tm.VerifyToken(noneTok); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("alg=none err = %v, want ErrInvalidToken", err)
	}
}

type fakeUserStore struct {
	users map[string]storage.User
}

func newFakeUserStore() *fakeUserStore {
	return &fakeUserStore{users: make(map[string]storage.User)}
}

func (f *fakeUserStore) CreateUser(_ context.Context, username, passwordHash string) (storage.User, error) {
	if _, exists := f.users[username]; exists {
		return storage.User{}, storage.ErrUsernameTaken
	}
	u := storage.User{
		ID:           uuid.New(),
		Username:     username,
		PasswordHash: passwordHash,
		CreatedAt:    time.Now().UTC(),
	}
	f.users[username] = u
	return u, nil
}

func (f *fakeUserStore) GetUserByUsername(_ context.Context, username string) (storage.User, error) {
	u, ok := f.users[username]
	if !ok {
		return storage.User{}, storage.ErrNotFound
	}
	return u, nil
}

func TestServiceRegisterAndLogin(t *testing.T) {
	store := newFakeUserStore()
	tm, err := NewTokenManager("0123456789abcdef0123456789abcdef", DefaultAccessTokenTTL)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	svc := NewService(store, tm)
	svc.WithArgon2Params(fastTestParams)
	ctx := context.Background()

	reg, err := svc.Register(ctx, "alice", "hunter2-secret")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if reg.User.Username != "alice" || reg.AccessToken == "" || reg.ExpiresIn != int64(DefaultAccessTokenTTL.Seconds()) {
		t.Fatalf("unexpected register result: %+v", reg)
	}

	// Duplicate registration returns storage.ErrUsernameTaken.
	if _, err := svc.Register(ctx, "alice", "hunter2-secret"); !errors.Is(err, storage.ErrUsernameTaken) {
		t.Fatalf("duplicate register err = %v, want ErrUsernameTaken", err)
	}

	// Valid login succeeds and returns verifiable token.
	login, err := svc.Login(ctx, "alice", "hunter2-secret")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	claims, err := tm.VerifyToken(login.AccessToken)
	if err != nil || claims.UserID != reg.User.ID {
		t.Fatalf("VerifyToken after login failed: (%+v, %v)", claims, err)
	}

	// Wrong password and missing user both return ErrInvalidCredentials.
	if _, err := svc.Login(ctx, "alice", "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("wrong password err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Login(ctx, "nobody", "hunter2-secret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("unknown user err = %v, want ErrInvalidCredentials", err)
	}
}
