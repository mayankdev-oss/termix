package storage

import (
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"github.com/mayankdev-oss/termix/migrations"
)

// RunMigrations applies all pending embedded SQL up-migrations to databaseURL.
func RunMigrations(databaseURL string) error {
	if databaseURL == "" {
		return errors.New("database URL is required")
	}

	srcDriver, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("init migration source: %w", err)
	}

	pgxURL, err := toPgxMigrateURL(databaseURL)
	if err != nil {
		_ = srcDriver.Close()
		return err
	}

	m, err := migrate.NewWithSourceInstance("iofs", srcDriver, pgxURL)
	if err != nil {
		_ = srcDriver.Close()
		return fmt.Errorf("init migrator: %w", err)
	}
	defer func() {
		_, _ = m.Close()
	}()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

func toPgxMigrateURL(raw string) (string, error) {
	const (
		postgresPrefix   = "postgres://"
		postgresqlPrefix = "postgresql://"
	)
	switch {
	case len(raw) >= len(postgresPrefix) && raw[:len(postgresPrefix)] == postgresPrefix:
		return "pgx5://" + raw[len(postgresPrefix):], nil
	case len(raw) >= len(postgresqlPrefix) && raw[:len(postgresqlPrefix)] == postgresqlPrefix:
		return "pgx5://" + raw[len(postgresqlPrefix):], nil
	default:
		return "", errors.New("database URL must use postgres:// or postgresql:// scheme")
	}
}
