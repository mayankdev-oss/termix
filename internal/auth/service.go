package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/storage"
)

// ErrInvalidCredentials indicates an unknown username or wrong password.
var ErrInvalidCredentials = errors.New("invalid username or password")

// UserStore defines the persistence operations required by Service.
type UserStore interface {
	CreateUser(ctx context.Context, username, passwordHash string) (storage.User, error)
	GetUserByUsername(ctx context.Context, username string) (storage.User, error)
}

// PublicUser exposes safe user fields (omitting PasswordHash).
type PublicUser struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
}

// Result holds the authenticated user and signed 7-day JWT access token.
type Result struct {
	User        PublicUser `json:"user"`
	AccessToken string     `json:"access_token"`
	ExpiresIn   int64      `json:"expires_in"`
}

// Service handles user registration and login using Argon2id and JWTs.
type Service struct {
	store  UserStore
	tokens *TokenManager
	params Argon2Params
}

// NewService creates an auth Service with default Argon2id parameters.
func NewService(store UserStore, tokens *TokenManager) *Service {
	return &Service{
		store:  store,
		tokens: tokens,
		params: DefaultArgon2Params(),
	}
}

// WithArgon2Params overrides Argon2id parameters (useful for fast deterministic unit tests).
func (s *Service) WithArgon2Params(params Argon2Params) {
	s.params = params
}

// Register validates credentials, hashes the password, creates the user, and issues a JWT.
func (s *Service) Register(ctx context.Context, username, password string) (Result, error) {
	if err := ValidateUsername(username); err != nil {
		return Result{}, err
	}
	if err := ValidatePassword(password); err != nil {
		return Result{}, err
	}

	hash, err := HashPasswordWithParams(password, s.params)
	if err != nil {
		return Result{}, err
	}

	user, err := s.store.CreateUser(ctx, username, hash)
	if err != nil {
		return Result{}, err
	}

	return s.issueResult(user)
}

// Login verifies username and password and issues a 7-day JWT.
func (s *Service) Login(ctx context.Context, username, password string) (Result, error) {
	if ValidateUsername(username) != nil || len(password) == 0 || len(password) > maxPasswordLen {
		return Result{}, ErrInvalidCredentials
	}

	user, err := s.store.GetUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return Result{}, ErrInvalidCredentials
		}
		return Result{}, fmt.Errorf("lookup user: %w", err)
	}

	ok, err := VerifyPassword(password, user.PasswordHash)
	if err != nil {
		return Result{}, fmt.Errorf("verify password: %w", err)
	}
	if !ok {
		return Result{}, ErrInvalidCredentials
	}

	return s.issueResult(user)
}

func (s *Service) issueResult(user storage.User) (Result, error) {
	token, _, err := s.tokens.IssueToken(user.ID, user.Username)
	if err != nil {
		return Result{}, err
	}
	return Result{
		User: PublicUser{
			ID:        user.ID,
			Username:  user.Username,
			CreatedAt: user.CreatedAt,
		},
		AccessToken: token,
		ExpiresIn:   s.tokens.TTLSeconds(),
	}, nil
}
