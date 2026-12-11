package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/mayankdev-oss/termix/internal/auth"
)

// Dependencies wires all handlers and middleware for the HTTP/WebSocket router.
type Dependencies struct {
	Auth      AuthService
	History   HistoryStore
	Tokens    *auth.TokenManager
	WSHandler http.Handler
	Logger    *slog.Logger
}

// NewRouter constructs the net/http handler tree with auth, recovery, and JSON logging middleware.
func NewRouter(deps Dependencies) http.Handler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	h := NewHandler(deps.Auth, deps.History, logger)
	requireAuth := RequireAuth(deps.Tokens)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.Healthz)
	mux.HandleFunc("POST /v1/auth/register", h.Register)
	mux.HandleFunc("POST /v1/auth/login", h.Login)

	mux.Handle("GET /v1/conversations", requireAuth(http.HandlerFunc(h.ListConversations)))
	mux.Handle("GET /v1/conversations/global", requireAuth(http.HandlerFunc(h.GetGlobalConversation)))
	mux.Handle("GET /v1/conversations/global/messages", requireAuth(http.HandlerFunc(h.ListGlobalMessages)))
	mux.Handle("GET /v1/conversations/{id}/messages", requireAuth(http.HandlerFunc(h.ListConversationMessages)))
	mux.Handle("POST /v1/dms", requireAuth(http.HandlerFunc(h.OpenDM)))

	if deps.WSHandler != nil {
		mux.Handle("GET /v1/ws", requireAuth(deps.WSHandler))
	}

	return LoggingMiddleware(logger)(RecoverMiddleware(logger)(mux))
}

// NewHTTPServer creates a configured net/http.Server with safe header timeouts.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// ServeWithGracefulShutdown runs srv until ctx is cancelled, then drains active requests within shutdownTimeout.
func ServeWithGracefulShutdown(ctx context.Context, srv *http.Server, shutdownTimeout time.Duration, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}

	errCh := make(chan error, 1)
	go func() {
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("http_server_shutting_down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
			return err
		}
		return <-errCh
	}
}
