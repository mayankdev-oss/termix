package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/auth"
	"github.com/mayankdev-oss/termix/internal/storage"
)

type fakeAuthService struct {
	registerFn func(ctx context.Context, username, password string) (auth.Result, error)
	loginFn    func(ctx context.Context, username, password string) (auth.Result, error)
}

func (f *fakeAuthService) Register(ctx context.Context, username, password string) (auth.Result, error) {
	return f.registerFn(ctx, username, password)
}

func (f *fakeAuthService) Login(ctx context.Context, username, password string) (auth.Result, error) {
	return f.loginFn(ctx, username, password)
}

type fakeHistoryStore struct {
	conv     storage.Conversation
	messages []storage.Message
	lastArg  storage.ListMessagesParams
}

func (f *fakeHistoryStore) GetGlobalChat(_ context.Context) (storage.Conversation, error) {
	return f.conv, nil
}

func (f *fakeHistoryStore) ListMessages(_ context.Context, params storage.ListMessagesParams) (storage.MessagePage, error) {
	f.lastArg = params
	return storage.MessagePage{Messages: f.messages}, nil
}

func newTestTokenManager(t *testing.T) *auth.TokenManager {
	t.Helper()
	tm, err := auth.NewTokenManager("0123456789abcdef0123456789abcdef", auth.DefaultAccessTokenTTL)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	return tm
}

func TestHealthzAndAuthEndpoints(t *testing.T) {
	tm := newTestTokenManager(t)
	userID := uuid.New()
	jwtToken, _, _ := tm.IssueToken(userID, "alice")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	authSvc := &fakeAuthService{
		registerFn: func(_ context.Context, username, _ string) (auth.Result, error) {
			if username == "taken" {
				return auth.Result{}, storage.ErrUsernameTaken
			}
			if username == "x" {
				return auth.Result{}, auth.ErrInvalidUsername
			}
			return auth.Result{
				User:        auth.PublicUser{ID: userID, Username: username, CreatedAt: time.Now().UTC()},
				AccessToken: jwtToken,
				ExpiresIn:   tm.TTLSeconds(),
			}, nil
		},
		loginFn: func(_ context.Context, username, password string) (auth.Result, error) {
			if username != "alice" || password != "secret123" {
				return auth.Result{}, auth.ErrInvalidCredentials
			}
			return auth.Result{
				User:        auth.PublicUser{ID: userID, Username: username, CreatedAt: time.Now().UTC()},
				AccessToken: jwtToken,
				ExpiresIn:   tm.TTLSeconds(),
			}, nil
		},
	}

	router := NewRouter(Dependencies{
		Auth:    authSvc,
		History: &fakeHistoryStore{},
		Tokens:  tm,
		Logger:  logger,
	})

	// /healthz
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}

	// Register 201
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/register", strings.NewReader(`{"username":"alice","password":"supersecretpassword"}`))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}

	// Register conflict 409
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/auth/register", strings.NewReader(`{"username":"taken","password":"supersecretpassword"}`))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate register status = %d, want 409", rec.Code)
	}

	// Register bad json / unknown field 400
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/auth/register", strings.NewReader(`{"username":"alice","password":"supersecretpassword","extra":1}`))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field register status = %d, want 400", rec.Code)
	}

	// Login 200 & 401
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/auth/login", strings.NewReader(`{"username":"alice","password":"secret123"}`))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login valid status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/auth/login", strings.NewReader(`{"username":"alice","password":"wrong"}`))
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login invalid status = %d, want 401", rec.Code)
	}

	// Verify logs never contain passwords or JWT tokens.
	logs := logBuf.String()
	for _, secret := range []string{"supersecretpassword", "secret123", jwtToken} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret %q leaked into slog output: %s", secret, logs)
		}
	}
}

func TestProtectedConversationAndMessagesEndpoints(t *testing.T) {
	tm := newTestTokenManager(t)
	userID := uuid.New()
	jwtToken, _, _ := tm.IssueToken(userID, "alice")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	history := &fakeHistoryStore{
		conv: storage.Conversation{
			ID:        storage.GlobalChatID,
			Type:      storage.GlobalChatType,
			Name:      storage.GlobalChatName,
			CreatedAt: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		},
		messages: []storage.Message{
			{
				ID:             1,
				ConversationID: storage.GlobalChatID,
				SenderID:       userID,
				SenderUsername: "alice",
				ClientMsgID:    uuid.New(),
				Content:        "hello",
				CreatedAt:      time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC),
			},
		},
	}

	router := NewRouter(Dependencies{
		Auth:    &fakeAuthService{},
		History: history,
		Tokens:  tm,
		Logger:  logger,
	})

	// Missing Authorization header -> 401
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conversations/global", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec.Code)
	}

	// ?token= query param forbidden even if Authorization header is set -> 401
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/conversations/global?token="+jwtToken, nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query token auth status = %d, want 401", rec.Code)
	}

	// Valid Bearer token -> 200 global conversation
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/conversations/global", nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("global conv status = %d, want 200", rec.Code)
	}

	// Valid Bearer token -> 200 messages with custom limit
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/conversations/global/messages?limit=25", nil)
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200", rec.Code)
	}
	if history.lastArg.Limit != 25 || history.lastArg.ConversationID != storage.GlobalChatID {
		t.Fatalf("unexpected ListMessages args: %+v", history.lastArg)
	}

	var decoded struct {
		Messages []messageDTO `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if len(decoded.Messages) != 1 || decoded.Messages[0].SenderUsername != "alice" || decoded.Messages[0].Content != "hello" {
		t.Fatalf("unexpected decoded messages: %+v", decoded.Messages)
	}

	// Invalid limit -> 400
	for _, badLimit := range []string{"0", "101", "abc"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/v1/conversations/global/messages?limit="+badLimit, nil)
		req.Header.Set("Authorization", "Bearer "+jwtToken)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("limit=%s status = %d, want 400", badLimit, rec.Code)
		}
	}

	// Logs must never leak Bearer JWT token.
	if strings.Contains(logBuf.String(), jwtToken) {
		t.Fatalf("Bearer JWT leaked in log output: %s", logBuf.String())
	}
}

func TestRecoverMiddlewareAndStatusRecorderUnwrap(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	base := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: base, status: http.StatusOK}
	if sr.Unwrap() != base {
		t.Fatal("statusRecorder.Unwrap did not return underlying ResponseWriter")
	}

	panicHandler := LoggingMiddleware(logger)(RecoverMiddleware(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(errors.New("boom"))
	})))
	rec := httptest.NewRecorder()
	panicHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", rec.Code)
	}
	if !strings.Contains(logBuf.String(), `"status":500`) {
		t.Fatalf("expected outer logger to record 500 status, got: %s", logBuf.String())
	}
}

func TestServeWithGracefulShutdown(t *testing.T) {
	srv := NewHTTPServer("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeWithGracefulShutdown(ctx, srv, time.Second, slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)))
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	if err := <-errCh; err != nil {
		t.Fatalf("ServeWithGracefulShutdown returned error: %v", err)
	}
}
