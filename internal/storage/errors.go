package storage

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrNotFound indicates the requested record does not exist.
	ErrNotFound = errors.New("record not found")
	// ErrUsernameTaken indicates a user with that username already exists.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrSessionTokenExists indicates a duplicate refresh token hash collision.
	ErrSessionTokenExists = errors.New("refresh token hash already exists")
	// ErrRefreshTokenReused indicates an already-revoked refresh token was replayed.
	ErrRefreshTokenReused = errors.New("refresh token reused")
	// ErrRefreshTokenExpired indicates the refresh session has expired.
	ErrRefreshTokenExpired = errors.New("refresh token expired")
	// ErrInvalidInput indicates a domain or database constraint validation failure.
	ErrInvalidInput = errors.New("invalid input")
)

const (
	pgCodeForeignKeyViolation = "23503"
	pgCodeUniqueViolation     = "23505"
	pgCodeCheckViolation      = "23514"
)

func mapPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	switch pgErr.Code {
	case pgCodeUniqueViolation:
		switch pgErr.ConstraintName {
		case "users_username_key":
			return ErrUsernameTaken
		case "sessions_refresh_token_hash_key":
			return ErrSessionTokenExists
		default:
			return fmt.Errorf("%w: %s", ErrInvalidInput, pgErr.ConstraintName)
		}
	case pgCodeCheckViolation, pgCodeForeignKeyViolation:
		return fmt.Errorf("%w: %s", ErrInvalidInput, pgErr.ConstraintName)
	default:
		return err
	}
}
