package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

const (
	configDirName   = "termix"
	sessionFileName = "session.json"
	dirMode         = 0o700
	fileMode        = 0o600
)

// ErrNoSession indicates no saved local session file exists.
var ErrNoSession = errors.New("no saved session")

// Session stores the authenticated user's minimal local CLI credentials.
type Session struct {
	ServerURL   string    `json:"server_url"`
	UserID      uuid.UUID `json:"user_id"`
	Username    string    `json:"username"`
	AccessToken string    `json:"access_token"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// IsExpired reports whether the saved JWT has expired as of now.
func (s Session) IsExpired(now time.Time) bool {
	if s.ExpiresAt.IsZero() {
		return false
	}
	return !s.ExpiresAt.After(now)
}

// DefaultPath returns os.UserConfigDir()/termix/session.json.
func DefaultPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(base, configDirName, sessionFileName), nil
}

// Store persists Session JSON to disk with strict 0600 file permissions.
type Store struct {
	path string
}

// NewStore constructs a Store writing to path.
func NewStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("session path is required")
	}
	return &Store{path: path}, nil
}

// NewDefaultStore constructs a Store using DefaultPath().
func NewDefaultStore() (*Store, error) {
	path, err := DefaultPath()
	if err != nil {
		return nil, err
	}
	return NewStore(path)
}

// Path returns the underlying session file path.
func (s *Store) Path() string {
	return s.path
}

// Load reads and validates the saved session from disk.
func (s *Store) Load() (Session, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Session{}, ErrNoSession
		}
		return Session{}, fmt.Errorf("read session: %w", err)
	}

	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return Session{}, fmt.Errorf("decode session: %w", err)
	}
	if sess.AccessToken == "" || sess.Username == "" || sess.UserID == uuid.Nil {
		return Session{}, errors.New("saved session is incomplete")
	}
	return sess, nil
}

// Save writes sess atomically with 0700 parent directory and 0600 file permissions.
func (s *Store) Save(sess Session) error {
	if sess.AccessToken == "" || sess.Username == "" || sess.UserID == uuid.Nil {
		return errors.New("session requires user_id, username, and access_token")
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	payload, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, "session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp session file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp session file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp session file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace session file: %w", err)
	}
	cleanup = false

	// Ensure final permissions remain 0600 after rename.
	_ = os.Chmod(s.path, fileMode)
	return nil
}

// Clear removes the local session file if present.
func (s *Store) Clear() error {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove session: %w", err)
	}
	return nil
}
