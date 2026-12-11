package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/client/api"
	clientauth "github.com/mayankdev-oss/termix/client/auth"
	"github.com/mayankdev-oss/termix/client/ws"
)

type fakeREST struct {
	baseURL  string
	loginFn  func(ctx context.Context, username, password string) (api.AuthResponse, error)
	regFn    func(ctx context.Context, username, password string) (api.AuthResponse, error)
	history  []api.Message
	lastUser string
}

func (f *fakeREST) BaseURL() string { return f.baseURL }

func (f *fakeREST) Register(ctx context.Context, username, password string) (api.AuthResponse, error) {
	f.lastUser = username
	return f.regFn(ctx, username, password)
}

func (f *fakeREST) Login(ctx context.Context, username, password string) (api.AuthResponse, error) {
	f.lastUser = username
	return f.loginFn(ctx, username, password)
}

func (f *fakeREST) ListGlobalMessages(_ context.Context, _ string, _ int) ([]api.Message, error) {
	return f.history, nil
}

type fakeStore struct {
	saved   *clientauth.Session
	cleared bool
}

func (f *fakeStore) Load() (clientauth.Session, error) {
	if f.saved == nil {
		return clientauth.Session{}, clientauth.ErrNoSession
	}
	return *f.saved, nil
}

func (f *fakeStore) Save(sess clientauth.Session) error {
	cp := sess
	f.saved = &cp
	return nil
}

func (f *fakeStore) Clear() error {
	f.saved = nil
	f.cleared = true
	return nil
}

type fakeWS struct {
	events  chan ws.Event
	sent    []string
	closed  bool
	started bool
}

func newFakeWS() *fakeWS {
	return &fakeWS{events: make(chan ws.Event, 8)}
}

func (f *fakeWS) Start()                  { f.started = true }
func (f *fakeWS) Events() <-chan ws.Event { return f.events }
func (f *fakeWS) Close() error {
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	return nil
}
func (f *fakeWS) SendText(_ context.Context, content string) (uuid.UUID, error) {
	f.sent = append(f.sent, content)
	return uuid.New(), nil
}

func TestAuthModeToggleAndRegisterLoginTransition(t *testing.T) {
	userID := uuid.New()
	store := &fakeStore{}
	fws := newFakeWS()
	rest := &fakeREST{
		baseURL: "http://localhost:8080",
		regFn: func(_ context.Context, username, password string) (api.AuthResponse, error) {
			if password != "secret123" {
				return api.AuthResponse{}, errors.New("invalid input")
			}
			return api.AuthResponse{
				User:        api.User{ID: userID, Username: username, CreatedAt: time.Now().UTC()},
				AccessToken: "jwt-reg",
				ExpiresIn:   3600,
			}, nil
		},
		loginFn: func(_ context.Context, username, password string) (api.AuthResponse, error) {
			if password != "secret123" {
				return api.AuthResponse{}, errors.New("invalid credentials")
			}
			return api.AuthResponse{
				User:        api.User{ID: userID, Username: username, CreatedAt: time.Now().UTC()},
				AccessToken: "jwt-123",
				ExpiresIn:   3600,
			}, nil
		},
	}

	m := NewModel(Config{
		REST:  rest,
		Store: store,
		WSFactory: func(_, _ string, _ ws.HistoryFetcher) (WSClient, error) {
			return fws, nil
		},
	})

	// First-run defaults to Create Account so new users just enter username & password.
	if m.screen != screenAuth || m.authMode != modeRegister || !strings.Contains(m.View(), "[ Create Account ]") {
		t.Fatalf("unexpected initial state: screen=%v mode=%v view=%s", m.screen, m.authMode, m.View())
	}

	// Toggle Create Account <-> Sign In with Ctrl+T.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlT})
	m = updated.(Model)
	if m.authMode != modeLogin || !strings.Contains(m.View(), "[ Sign In ]") {
		t.Fatalf("expected Sign In tab active after Ctrl+T")
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlT})
	m = updated.(Model)
	if m.authMode != modeRegister {
		t.Fatalf("expected Register mode after second Ctrl+T")
	}

	// Type username -> Tab -> password -> Enter (registers user and enters chat).
	m.userInput.SetValue("alice")
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(Model)
	m.passInput.SetValue("secret123")
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected auth command on submit")
	}

	authMsg := cmd()
	updated, nextCmd := m.Update(authMsg)
	m = updated.(Model)
	if m.screen != screenChat || m.session == nil || m.session.Username != "alice" {
		t.Fatalf("expected screenChat with alice session, got screen=%v sess=%+v", m.screen, m.session)
	}
	if store.saved == nil || store.saved.AccessToken != "jwt-reg" {
		t.Fatalf("expected registered session saved to store, got %+v", store.saved)
	}
	if nextCmd == nil {
		t.Fatal("expected WS startup command after auth success")
	}
}

func TestChatViewEventsSendAndLogout(t *testing.T) {
	fws := newFakeWS()
	store := &fakeStore{}
	sess := clientauth.Session{
		ServerURL:   "http://localhost:8080",
		UserID:      uuid.New(),
		Username:    "alice",
		AccessToken: "jwt-123",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}

	m := NewModel(Config{
		REST:    &fakeREST{baseURL: "http://localhost:8080"},
		Store:   store,
		Session: &sess,
		WSFactory: func(_, _ string, _ ws.HistoryFetcher) (WSClient, error) {
			return fws, nil
		},
	})
	if m.screen != screenChat {
		t.Fatalf("expected auto-resume directly into screenChat")
	}

	// Simulate window resize + WS ready + connected history + live message.
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(Model)
	updated, _ = m.Update(wsReadyMsg{gen: m.wsGen, client: fws})
	m = updated.(Model)

	ts := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	updated, _ = m.Update(wsEventMsg{
		gen: m.wsGen,
		ok:  true,
		ev: ws.Event{
			Kind:        ws.EventConnected,
			OnlineCount: 3,
			History: []api.Message{
				{ID: 1, SenderUsername: "bob", Content: "earlier message", CreatedAt: ts},
			},
		},
	})
	m = updated.(Model)

	updated, _ = m.Update(wsEventMsg{
		gen: m.wsGen,
		ok:  true,
		ev: ws.Event{
			Kind:    ws.EventMessageCreated,
			Message: &api.Message{ID: 2, SenderUsername: "alice", Content: "hello chat", CreatedAt: ts},
		},
	})
	m = updated.(Model)

	// Duplicate ID should deduplicate cleanly.
	updated, _ = m.Update(wsEventMsg{
		gen: m.wsGen,
		ok:  true,
		ev: ws.Event{
			Kind:    ws.EventMessageCreated,
			Message: &api.Message{ID: 2, SenderUsername: "alice", Content: "hello chat", CreatedAt: ts},
		},
	})
	m = updated.(Model)
	if len(m.messages) != 2 {
		t.Fatalf("expected 2 deduplicated messages, got %d", len(m.messages))
	}

	view := m.View()
	for _, want := range []string{"TERMIX v0.1.0", "@alice", "online: 3", "earlier message", "hello chat"} {
		if !strings.Contains(view, want) {
			t.Errorf("chat View() missing %q:\n%s", want, view)
		}
	}

	// Send chat message via composer.
	m.composer.SetValue("ping everyone")
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected sendTextCmd")
	}
	_ = cmd()
	if len(fws.sent) != 1 || fws.sent[0] != "ping everyone" {
		t.Fatalf("expected WS SendText 'ping everyone', got %v", fws.sent)
	}

	// /logout clears session, closes WS, and returns to screenAuth.
	m.composer.SetValue("/logout")
	updated, logoutCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if logoutCmd != nil {
		_ = logoutCmd()
	}
	if m.screen != screenAuth || !store.cleared || !fws.closed {
		t.Fatalf("expected clean logout -> auth screen (screen=%v cleared=%v closed=%v)", m.screen, store.cleared, fws.closed)
	}

	if got := sanitizeTerminalText("hi\x1b[31mred\nnext"); got != "hi[31mred next" {
		t.Fatalf("sanitizeTerminalText = %q", got)
	}
}
