package ws

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/client/api"
	"github.com/mayankdev-oss/termix/internal/auth"
	"github.com/mayankdev-oss/termix/internal/chat"
	"github.com/mayankdev-oss/termix/internal/httpapi"
	"github.com/mayankdev-oss/termix/internal/realtime"
	"github.com/mayankdev-oss/termix/internal/storage"
)

type memChatStore struct {
	mu       sync.Mutex
	nextID   int64
	names    map[uuid.UUID]string
	messages []storage.Message
	byKey    map[string]storage.Message
}

func newMemChatStore() *memChatStore {
	return &memChatStore{
		names: make(map[uuid.UUID]string),
		byKey: make(map[string]storage.Message),
	}
}

func (m *memChatStore) GetGlobalChat(_ context.Context) (storage.Conversation, error) {
	return storage.Conversation{
		ID:        storage.GlobalChatID,
		Type:      storage.GlobalChatType,
		Name:      storage.GlobalChatName,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (m *memChatStore) GetOrCreateDM(_ context.Context, _ uuid.UUID, _ string) (storage.Conversation, error) {
	return storage.Conversation{}, storage.ErrNotFound
}

func (m *memChatStore) IsConversationMember(_ context.Context, convID, _ uuid.UUID) (bool, error) {
	return convID == storage.GlobalChatID, nil
}

func (m *memChatStore) ListUserConversations(_ context.Context, _ uuid.UUID) ([]storage.Conversation, error) {
	g, _ := m.GetGlobalChat(context.Background())
	return []storage.Conversation{g}, nil
}

func (m *memChatStore) ListMessages(_ context.Context, params storage.ListMessagesParams) (storage.MessagePage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := params.Limit
	if limit <= 0 || limit > len(m.messages) {
		limit = len(m.messages)
	}
	start := len(m.messages) - limit
	cp := append([]storage.Message(nil), m.messages[start:]...)
	return storage.MessagePage{Messages: cp}, nil
}

func (m *memChatStore) CreateMessageIdempotent(_ context.Context, convID, senderID, clientMsgID uuid.UUID, content string) (storage.Message, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := convID.String() + ":" + senderID.String() + ":" + clientMsgID.String()
	if existing, ok := m.byKey[key]; ok {
		return existing, false, nil
	}
	m.nextID++
	msg := storage.Message{
		ID:             m.nextID,
		ConversationID: convID,
		SenderID:       senderID,
		SenderUsername: m.names[senderID],
		ClientMsgID:    clientMsgID,
		Content:        content,
		CreatedAt:      time.Now().UTC(),
	}
	m.byKey[key] = msg
	m.messages = append(m.messages, msg)
	return msg, true, nil
}

func TestWSURLFromBaseAndBackoffDelay(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://localhost:8080", "ws://localhost:8080/v1/ws"},
		{"https://chat.example.com/", "wss://chat.example.com/v1/ws"},
		{"https://chat.example.com/prefix/", "wss://chat.example.com/prefix/v1/ws"},
	}
	for _, tc := range cases {
		got, err := WSURLFromBase(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("WSURLFromBase(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := WSURLFromBase("ftp://example.com"); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}

	if d := BackoffDelay(0, 100*time.Millisecond, time.Second); d != 100*time.Millisecond {
		t.Errorf("attempt 0 = %v, want 100ms", d)
	}
	if d := BackoffDelay(2, 100*time.Millisecond, time.Second); d != 400*time.Millisecond {
		t.Errorf("attempt 2 = %v, want 400ms", d)
	}
	if d := BackoffDelay(10, 100*time.Millisecond, time.Second); d != time.Second {
		t.Errorf("attempt 10 = %v, want capped 1s", d)
	}
}

func TestClientSendValidationAndDisconnected(t *testing.T) {
	c, err := NewClient(Config{
		BaseURL:     "http://localhost:8080",
		AccessToken: "tok",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()

	if _, err := c.SendText(context.Background(), "   "); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty SendText = %v, want ErrEmptyMessage", err)
	}
	if _, err := c.SendText(context.Background(), "hello"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("disconnected SendText = %v, want ErrNotConnected", err)
	}
}

func TestClientConnectSendAndReconnectReloadsHistory(t *testing.T) {
	store := newMemChatStore()
	aliceID := uuid.New()
	store.names[aliceID] = "alice"
	store.messages = append(store.messages, storage.Message{
		ID:             1,
		ConversationID: storage.GlobalChatID,
		SenderID:       aliceID,
		SenderUsername: "alice",
		ClientMsgID:    uuid.New(),
		Content:        "initial history",
		CreatedAt:      time.Now().UTC(),
	})
	store.nextID = 1

	tm, err := auth.NewTokenManager("0123456789abcdef0123456789abcdef", auth.DefaultAccessTokenTTL)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	token, _, _ := tm.IssueToken(aliceID, "alice")

	hub := realtime.NewHub()
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	wsHandler := httpapi.NewWSHandler(hub, chat.NewService(store), httpapi.WSConfig{
		PingInterval: time.Minute,
		WriteTimeout: 2 * time.Second,
		Logger:       logger,
	})

	var sawAuthHeader atomic.Bool
	baseRouter := httpapi.NewRouter(httpapi.Dependencies{
		Auth:      nil,
		History:   store,
		Tokens:    tm,
		WSHandler: wsHandler,
		Logger:    logger,
	})
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/ws" && r.Header.Get("Authorization") == "Bearer "+token {
			sawAuthHeader.Store(true)
		}
		baseRouter.ServeHTTP(w, r)
	})

	srv := httptest.NewServer(wrapped)
	defer srv.Close()

	restClient, err := api.NewClient(srv.URL)
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}

	wsClient, err := NewClient(Config{
		BaseURL:        srv.URL,
		AccessToken:    token,
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     80 * time.Millisecond,
		FetchHistory: func(ctx context.Context) ([]api.Message, error) {
			return restClient.ListGlobalMessages(ctx, token, 50)
		},
	})
	if err != nil {
		t.Fatalf("ws.NewClient: %v", err)
	}
	wsClient.Start()
	defer func() { _ = wsClient.Close() }()

	waitEvent := func(kind EventKind) Event {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev, ok := <-wsClient.Events():
				if !ok {
					t.Fatalf("events channel closed before receiving %v", kind)
				}
				if ev.Kind == kind {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event kind %v", kind)
			}
		}
	}

	// Initial connect loads initial history via REST.
	conn1 := waitEvent(EventConnected)
	if !sawAuthHeader.Load() {
		t.Fatal("expected Authorization: Bearer header on /v1/ws upgrade")
	}
	if len(conn1.History) != 1 || conn1.History[0].Content != "initial history" {
		t.Fatalf("unexpected initial history: %+v", conn1.History)
	}

	// Send live message -> receive ack + created.
	clientMsgID, err := wsClient.SendText(context.Background(), "live message")
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	ack := waitEvent(EventMessageAck)
	if ack.Ack == nil || ack.Ack.ClientMsgID != clientMsgID || ack.Ack.MessageID != 2 {
		t.Fatalf("unexpected ack: %+v", ack.Ack)
	}
	created := waitEvent(EventMessageCreated)
	if created.Message == nil || created.Message.Content != "live message" {
		t.Fatalf("unexpected created event: %+v", created.Message)
	}

	// Simulate a message persisted while the client drops and reconnects.
	_, _, err = store.CreateMessageIdempotent(context.Background(), storage.GlobalChatID, aliceID, uuid.New(), "missed while offline")
	if err != nil {
		t.Fatalf("seed missed message: %v", err)
	}
	hub.CloseAll()
	waitEvent(EventDisconnected)

	// Client reconnects via exponential backoff and reloads latest 50 messages including missed message.
	conn2 := waitEvent(EventConnected)
	if len(conn2.History) != 3 || conn2.History[2].Content != "missed while offline" {
		t.Fatalf("expected reloaded history with missed message, got %+v", conn2.History)
	}

	// Live send works after reconnect too.
	if _, err := wsClient.SendText(context.Background(), "after reconnect"); err != nil {
		t.Fatalf("SendText after reconnect: %v", err)
	}
	createdAfter := waitEvent(EventMessageCreated)
	if createdAfter.Message == nil || createdAfter.Message.Content != "after reconnect" {
		t.Fatalf("unexpected post-reconnect message: %+v", createdAfter.Message)
	}
}
