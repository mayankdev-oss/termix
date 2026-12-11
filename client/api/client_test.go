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
	dms      map[string]storage.Conversation
	members  map[string]bool
	messages []storage.Message
}

func newMemRepo() *memRepo {
	return &memRepo{
		users:   make(map[string]storage.User),
		dms:     make(map[string]storage.Conversation),
		members: make(map[string]bool),
	}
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
	var filtered []storage.Message
	for _, msg := range m.messages {
		if msg.ConversationID == params.ConversationID {
			filtered = append(filtered, msg)
		}
	}
	limit := params.Limit
	if limit <= 0 || limit > len(filtered) {
		limit = len(filtered)
	}
	start := len(filtered) - limit
	return storage.MessagePage{Messages: filtered[start:]}, nil
}

func (m *memRepo) GetOrCreateDM(_ context.Context, requesterID uuid.UUID, targetUsername string) (storage.Conversation, error) {
	target, ok := m.users[targetUsername]
	if !ok {
		return storage.Conversation{}, storage.ErrNotFound
	}
	if conv, exists := m.dms[targetUsername]; exists {
		return conv, nil
	}
	conv := storage.Conversation{
		ID:           uuid.New(),
		Type:         storage.DMChatType,
		Name:         "@" + targetUsername,
		PeerUserID:   &target.ID,
		PeerUsername: targetUsername,
		CreatedAt:    time.Now().UTC(),
	}
	m.dms[targetUsername] = conv
	m.members[conv.ID.String()+":"+requesterID.String()] = true
	m.members[conv.ID.String()+":"+target.ID.String()] = true
	return conv, nil
}

func (m *memRepo) IsConversationMember(_ context.Context, convID, userID uuid.UUID) (bool, error) {
	if convID == storage.GlobalChatID {
		return true, nil
	}
	return m.members[convID.String()+":"+userID.String()], nil
}

func (m *memRepo) ListUserConversations(_ context.Context, _ uuid.UUID) ([]storage.Conversation, error) {
	g, _ := m.GetGlobalChat(context.Background())
	out := []storage.Conversation{g}
	for _, dm := range m.dms {
		out = append(out, dm)
	}
	return out, nil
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

	// Register bob and test DM REST calls.
	bob, err := client.Register(ctx, "bob", "hunter2-secret")
	if err != nil {
		t.Fatalf("Register bob: %v", err)
	}
	dmConv, err := client.OpenDM(ctx, login.AccessToken, "bob")
	if err != nil || dmConv.PeerUsername != "bob" {
		t.Fatalf("OpenDM = (%+v, %v)", dmConv, err)
	}
	convs, err := client.ListConversations(ctx, login.AccessToken)
	if err != nil || len(convs) != 2 {
		t.Fatalf("ListConversations = (%+v, %v), want 2", convs, err)
	}
	repo.messages = append(repo.messages, storage.Message{
		ID:             2,
		ConversationID: dmConv.ID,
		SenderID:       bob.User.ID,
		SenderUsername: "bob",
		ClientMsgID:    uuid.New(),
		Content:        "dm note",
		CreatedAt:      time.Now().UTC(),
	})
	dmMsgs, err := client.ListConversationMessages(ctx, login.AccessToken, dmConv.ID, 50)
	if err != nil || len(dmMsgs) != 1 || dmMsgs[0].Content != "dm note" {
		t.Fatalf("ListConversationMessages = (%+v, %v)", dmMsgs, err)
	}

	// Unauthorized call returns 401 APIError.
	_, err = client.ListGlobalMessages(ctx, "", 10)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized err = %v, want 401", err)
	}
}
