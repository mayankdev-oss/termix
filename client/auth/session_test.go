package auth

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestStoreSaveLoadClearAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termix", "session.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, err := store.Load(); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Load missing = %v, want ErrNoSession", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	want := Session{
		ServerURL:   "http://localhost:8080",
		UserID:      uuid.New(),
		Username:    "alice",
		AccessToken: "jwt.token.value",
		ExpiresAt:   now.Add(7 * 24 * time.Hour),
	}

	if err := store.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.UserID != want.UserID || got.Username != want.Username || got.AccessToken != want.AccessToken || got.ServerURL != want.ServerURL {
		t.Fatalf("loaded session mismatch: got %+v, want %+v", got, want)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("file permissions = %o, want 0600", perm)
		}
	}

	if err := store.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Load after Clear = %v, want ErrNoSession", err)
	}
	if err := store.Clear(); err != nil {
		t.Fatalf("second Clear should ignore missing file: %v", err)
	}
}

func TestStoreValidationAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	store, _ := NewStore(path)

	if err := store.Save(Session{Username: "alice"}); err == nil {
		t.Fatal("expected error saving incomplete session")
	}

	if err := os.WriteFile(path, []byte("{bad-json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := store.Load(); err == nil {
		t.Fatal("expected error loading corrupt JSON")
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if !(Session{ExpiresAt: now}).IsExpired(now) {
		t.Fatal("expected session at exact expiry to be expired")
	}
	if (Session{ExpiresAt: now.Add(time.Minute)}).IsExpired(now) {
		t.Fatal("expected future session not to be expired")
	}

	defPath, err := DefaultPath()
	if err != nil {
		t.Fatalf("DefaultPath: %v", err)
	}
	if !strings.HasSuffix(defPath, filepath.Join("termix", "session.json")) {
		t.Fatalf("unexpected DefaultPath: %q", defPath)
	}
}
