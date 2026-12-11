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
	baseURL   string
	loginFn   func(ctx context.Context, username, password string) (api.AuthResponse, error)
	regFn     func(ctx context.Context, username, password string) (api.AuthResponse, error)
	history   []api.Message
	byConv    map[uuid.UUID][]api.Message
	dmConvs   map[string]api.Conversation
	lastUser  string
	openDMErr error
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

func (f *fakeREST) ListConversationMessages(_ context.Context, _ string, convID uuid.UUID, _ int) ([]api.Message, error) {
	if f.byConv != nil {
		return f.byConv[convID], nil
	}
	return nil, nil
}

func (f *fakeREST) OpenDM(_ context.Context, _ string, targetUsername string) (api.Conversation, error) {
	if f.openDMErr != nil {
		return api.Conversation{}, f.openDMErr
	}
	if c, ok := f.dmConvs[targetUsername]; ok {
		return c, nil
	}
	return api.Conversation{}, errors.New("user not found")
}

func (f *fakeREST) ListConversations(_ context.Context, _ string) ([]api.Conversation, error) {
	out := []api.Conversation{{ID: ws.GlobalChatID, Type: "global", Name: "Global Chat"}}
	for _, c := range f.dmConvs {
		out = append(out, c)
	}
	return out, nil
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

type fakeSentMsg struct {
	convID  uuid.UUID
	content string
}

type fakeWS struct {
	events     chan ws.Event
	sent       []fakeSentMsg
	subscribed []uuid.UUID
	closed     bool
	started    bool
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
func (f *fakeWS) Subscribe(_ context.Context, convID uuid.UUID) error {
	f.subscribed = append(f.subscribed, convID)
	return nil
}
func (f *fakeWS) SendTextTo(_ context.Context, convID uuid.UUID, content string) (uuid.UUID, error) {
	f.sent = append(f.sent, fakeSentMsg{convID: convID, content: content})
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

func TestChatViewEventsDMSwitchUnreadAndLogout(t *testing.T) {
	fws := newFakeWS()
	store := &fakeStore{}
	dmID := uuid.New()
	ts := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	rest := &fakeREST{
		baseURL: "http://localhost:8080",
		dmConvs: map[string]api.Conversation{
			"bob": {ID: dmID, Type: "dm", Name: "@bob", PeerUsername: "bob"},
		},
		byConv: map[uuid.UUID][]api.Message{
			dmID: {{ID: 10, ConversationID: dmID, SenderUsername: "bob", Content: "dm history", CreatedAt: ts}},
		},
	}

	sess := clientauth.Session{
		ServerURL:   "http://localhost:8080",
		UserID:      uuid.New(),
		Username:    "alice",
		AccessToken: "jwt-123",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}

	m := NewModel(Config{
		REST:    rest,
		Store:   store,
		Session: &sess,
		WSFactory: func(_, _ string, _ ws.HistoryFetcher) (WSClient, error) {
			return fws, nil
		},
	})
	if m.screen != screenChat {
		t.Fatalf("expected auto-resume directly into screenChat")
	}

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	m = updated.(Model)
	updated, _ = m.Update(wsReadyMsg{gen: m.wsGen, client: fws})
	m = updated.(Model)

	updated, _ = m.Update(wsEventMsg{
		gen: m.wsGen,
		ok:  true,
		ev: ws.Event{
			Kind:        ws.EventConnected,
			OnlineCount: 3,
			History: []api.Message{
				{ID: 1, ConversationID: ws.GlobalChatID, SenderUsername: "bob", Content: "earlier message", CreatedAt: ts},
			},
		},
	})
	m = updated.(Model)

	// Live Global message + duplicate check.
	for range 2 {
		updated, _ = m.Update(wsEventMsg{
			gen: m.wsGen,
			ok:  true,
			ev: ws.Event{
				Kind:    ws.EventMessageCreated,
				Message: &api.Message{ID: 2, ConversationID: ws.GlobalChatID, SenderUsername: "alice", Content: "hello chat", CreatedAt: ts},
			},
		})
		m = updated.(Model)
	}
	if len(m.messagesByConv[ws.GlobalChatID]) != 2 {
		t.Fatalf("expected 2 deduplicated global messages, got %d", len(m.messagesByConv[ws.GlobalChatID]))
	}

	// Incoming DM while viewing Global Chat increments unread badge without polluting Global viewport.
	updated, _ = m.Update(wsEventMsg{
		gen: m.wsGen,
		ok:  true,
		ev: ws.Event{
			Kind:    ws.EventMessageCreated,
			Message: &api.Message{ID: 11, ConversationID: dmID, SenderUsername: "bob", Content: "psst", CreatedAt: ts},
		},
	})
	m = updated.(Model)
	view := m.View()
	for _, want := range []string{"TERMIX v0.2.0", "Global Chat", "@alice", "online: 3", "unread: @bob(1)", "earlier message", "hello chat"} {
		if !strings.Contains(view, want) {
			t.Errorf("chat View() missing %q:\n%s", want, view)
		}
	}

	// Switch to DM via /dm @bob -> loads DM history, clears unread, subscribes on WS.
	m.composer.SetValue("/dm @bob")
	updated, dmCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if dmCmd == nil {
		t.Fatal("expected openDMCmd")
	}
	updated, _ = m.Update(dmCmd())
	m = updated.(Model)

	if m.activeConvID != dmID || m.activeLabel != "DM @bob" || m.unreadCounts[dmID] != 0 {
		t.Fatalf("expected active DM @bob, got id=%s label=%q unread=%d", m.activeConvID, m.activeLabel, m.unreadCounts[dmID])
	}
	if !strings.Contains(m.View(), "dm history") || !strings.Contains(m.View(), "psst") {
		t.Fatalf("DM viewport missing history/live msg:\n%s", m.View())
	}

	// Send message inside DM targets dmID.
	m.composer.SetValue("secret reply")
	updated, sendCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	_ = sendCmd()
	if len(fws.sent) != 1 || fws.sent[0].convID != dmID || fws.sent[0].content != "secret reply" {
		t.Fatalf("unexpected DM SendTextTo: %+v", fws.sent)
	}

	// /dms prints active DM summary.
	m.composer.SetValue("/dms")
	updated, listCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	updated, _ = m.Update(listCmd())
	m = updated.(Model)
	if !strings.Contains(m.View(), "DMs: @bob") {
		t.Fatalf("expected /dms summary in view:\n%s", m.View())
	}

	// /global switches back to Global Chat.
	m.composer.SetValue("/global")
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if m.activeConvID != ws.GlobalChatID || m.activeLabel != "Global Chat" {
		t.Fatalf("expected Global Chat after /global, got %s %q", m.activeConvID, m.activeLabel)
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
