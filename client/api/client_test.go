package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/auth"
	"github.com/mayankdev-oss/termix/internal/httpapi"
	"github.com/mayankdev-oss/termix/internal/storage"
)

type memRepo struct {
	users    map[string]storage.User
	messages []storage.Message
}

func newMemRepo() *memRepo {
	return &memRepo{users: make(map[string]storage.User)}
}

func (m *memRepo) CreateUser(_ context.Context, username, passwordHash string) (storage.User, error) {
	if _, ok := m.users[username]; ok {
		return storage.User{}, storage.ErrUsernameTaken
	}
	u := storage.User{
		ID:           uuid.New(),
		Username:     username,
		PasswordHash: passwordHash,
		CreatedAt:    time.Now().UTC(),
	}
	m.users[username] = u
	return u, nil
}

func (m *memRepo) GetUserByUsername(_ context.Context, username string) (storage.User, error) {
	u, ok := m.users[username]
	if !ok {
		return storage.User{}, storage.ErrNotFound
	}
	return u, nil
}

func (m *memRepo) GetGlobalChat(_ context.Context) (storage.Conversation, error) {
	return storage.Conversation{
		ID:        storage.GlobalChatID,
		Type:      storage.GlobalChatType,
		Name:      storage.GlobalChatName,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (m *memRepo) ListMessages(_ context.Context, params storage.ListMessagesParams) (storage.MessagePage, error) {
	limit := params.Limit
	if limit <= 0 || limit > len(m.messages) {
		limit = len(m.messages)
	}
	start := len(m.messages) - limit
	return storage.MessagePage{Messages: m.messages[start:]}, nil
}

func TestClientAgainstHTTPAPIRouter(t *testing.T) {
	repo := newMemRepo()
	tm, err := auth.NewTokenManager("0123456789abcdef0123456789abcdef", auth.DefaultAccessTokenTTL)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	authSvc := auth.NewService(repo, tm)
	authSvc.WithArgon2Params(auth.Argon2Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	})

	router := httpapi.NewRouter(httpapi.Dependencies{
		Auth:    authSvc,
		History: repo,
		Tokens:  tm,
		Logger:  slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
	})
	srv := httptest.NewServer(router)
	defer srv.Close()

	if _, err := NewClient("not-a-url"); err == nil {
		t.Fatal("expected error for invalid base URL")
	}

	client, err := NewClient(srv.URL + "/")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}

	reg, err := client.Register(ctx, "alice", "hunter2-secret")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if reg.User.Username != "alice" || reg.AccessToken == "" {
		t.Fatalf("unexpected register response: %+v", reg)
	}

	// Duplicate register returns *APIError with 409 username_taken.
	_, err = client.Register(ctx, "alice", "hunter2-secret")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != "username_taken" {
		t.Fatalf("duplicate register err = %v, want 409 username_taken", err)
	}

	login, err := client.Login(ctx, "alice", "hunter2-secret")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	repo.messages = append(repo.messages, storage.Message{
		ID:             1,
		ConversationID: storage.GlobalChatID,
		SenderID:       reg.User.ID,
		SenderUsername: "alice",
		ClientMsgID:    uuid.New(),
		Content:        "first message",
		CreatedAt:      time.Now().UTC(),
	})

	conv, err := client.GetGlobalConversation(ctx, login.AccessToken)
	if err != nil {
		t.Fatalf("GetGlobalConversation: %v", err)
	}
	if conv.ID != storage.GlobalChatID {
		t.Fatalf("conv.ID = %s, want %s", conv.ID, storage.GlobalChatID)
	}

	msgs, err := client.ListGlobalMessages(ctx, login.AccessToken, 50)
	if err != nil {
		t.Fatalf("ListGlobalMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "first message" {
		t.Fatalf("unexpected messages: %+v", msgs)
	}

	// Unauthorized call returns 401 APIError.
	_, err = client.ListGlobalMessages(ctx, "", 10)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized err = %v, want 401", err)
	}
}
