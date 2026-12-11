package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/auth"
	"github.com/mayankdev-oss/termix/internal/storage"
)

const maxAuthBodyBytes = 8 * 1024

// AuthService defines user registration and login operations needed by HTTP handlers.
type AuthService interface {
	Register(ctx context.Context, username, password string) (auth.Result, error)
	Login(ctx context.Context, username, password string) (auth.Result, error)
}

// HistoryStore defines conversation management and message history queries.
type HistoryStore interface {
	GetGlobalChat(ctx context.Context) (storage.Conversation, error)
	ListMessages(ctx context.Context, params storage.ListMessagesParams) (storage.MessagePage, error)
	GetOrCreateDM(ctx context.Context, requesterID uuid.UUID, targetUsername string) (storage.Conversation, error)
	IsConversationMember(ctx context.Context, conversationID, userID uuid.UUID) (bool, error)
	ListUserConversations(ctx context.Context, userID uuid.UUID) ([]storage.Conversation, error)
}

// Handler implements Termix REST v1 endpoints.
type Handler struct {
	auth    AuthService
	history HistoryStore
	logger  *slog.Logger
}

// NewHandler constructs a Handler wired with auth and history dependencies.
func NewHandler(authSvc AuthService, history HistoryStore, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		auth:    authSvc,
		history: history,
		logger:  logger,
	}
}

type credentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type openDMRequest struct {
	Username string `json:"username"`
}

type conversationDTO struct {
	ID           uuid.UUID `json:"id"`
	Type         string    `json:"type"`
	Name         string    `json:"name"`
	PeerUsername string    `json:"peer_username,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

type messageDTO struct {
	ID             int64     `json:"id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	SenderID       uuid.UUID `json:"sender_id"`
	SenderUsername string    `json:"sender_username"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Healthz reports server readiness.
func (h *Handler) Healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Register creates a new user account and returns a 7-day JWT.
func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := decodeJSON(w, r, &req, maxAuthBodyBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	res, err := h.auth.Register(r.Context(), req.Username, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidUsername), errors.Is(err, auth.ErrInvalidPassword):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		case errors.Is(err, storage.ErrUsernameTaken):
			writeError(w, http.StatusConflict, "username_taken", "username is already taken")
		default:
			h.logger.Error("register_failed", slog.String("error", err.Error()))
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to register user")
		}
		return
	}

	writeJSON(w, http.StatusCreated, res)
}

// Login verifies user credentials and returns a 7-day JWT.
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := decodeJSON(w, r, &req, maxAuthBodyBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	res, err := h.auth.Login(r.Context(), req.Username, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
			return
		}
		h.logger.Error("login_failed", slog.String("error", err.Error()))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to login")
		return
	}

	writeJSON(w, http.StatusOK, res)
}

// GetGlobalConversation returns metadata for the seeded Global Chat conversation.
func (h *Handler) GetGlobalConversation(w http.ResponseWriter, r *http.Request) {
	conv, err := h.history.GetGlobalChat(r.Context())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "global conversation not found")
			return
		}
		h.logger.Error("get_global_conversation_failed", slog.String("error", err.Error()))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load conversation")
		return
	}

	writeJSON(w, http.StatusOK, map[string]conversationDTO{
		"conversation": toConversationDTO(conv),
	})
}

// OpenDM resolves or creates a 1-to-1 direct message conversation with a target username.
func (h *Handler) OpenDM(w http.ResponseWriter, r *http.Request) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req openDMRequest
	if err := decodeJSON(w, r, &req, maxAuthBodyBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	target := strings.TrimSpace(req.Username)
	if err := auth.ValidateUsername(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	conv, err := h.history.GetOrCreateDM(r.Context(), principal.UserID, target)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			writeError(w, http.StatusNotFound, "user_not_found", "target user not found")
		case errors.Is(err, storage.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			h.logger.Error("open_dm_failed", slog.String("error", err.Error()))
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to open direct message")
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]conversationDTO{
		"conversation": toConversationDTO(conv),
	})
}

// ListConversations returns Global Chat and all DM conversations the authenticated user belongs to.
func (h *Handler) ListConversations(w http.ResponseWriter, r *http.Request) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	convs, err := h.history.ListUserConversations(r.Context(), principal.UserID)
	if err != nil {
		h.logger.Error("list_conversations_failed", slog.String("error", err.Error()))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list conversations")
		return
	}

	dtos := make([]conversationDTO, 0, len(convs))
	for _, c := range convs {
		dtos = append(dtos, toConversationDTO(c))
	}
	writeJSON(w, http.StatusOK, map[string][]conversationDTO{
		"conversations": dtos,
	})
}

// ListGlobalMessages returns the latest messages (default 50, max 100) in Global Chat ordered ascending by ID.
func (h *Handler) ListGlobalMessages(w http.ResponseWriter, r *http.Request) {
	h.listMessagesForConversation(w, r, storage.GlobalChatID)
}

// ListConversationMessages returns the latest messages for an authorized conversation (Global Chat or DM).
func (h *Handler) ListConversationMessages(w http.ResponseWriter, r *http.Request) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	convID, err := uuid.Parse(r.PathValue("id"))
	if err != nil || convID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "invalid conversation id")
		return
	}

	allowed, err := h.history.IsConversationMember(r.Context(), convID, principal.UserID)
	if err != nil {
		h.logger.Error("check_membership_failed", slog.String("error", err.Error()))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to authorize conversation")
		return
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "forbidden", "not a member of conversation")
		return
	}

	h.listMessagesForConversation(w, r, convID)
}

func (h *Handler) listMessagesForConversation(w http.ResponseWriter, r *http.Request, conversationID uuid.UUID) {
	limit := storage.DefaultMessageLimit
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > storage.MaxMessageLimit {
			writeError(w, http.StatusBadRequest, "invalid_input", "limit must be an integer between 1 and 100")
			return
		}
		limit = parsed
	}

	page, err := h.history.ListMessages(r.Context(), storage.ListMessagesParams{
		ConversationID: conversationID,
		Limit:          limit,
	})
	if err != nil {
		h.logger.Error("list_messages_failed", slog.String("error", err.Error()))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list messages")
		return
	}

	dtos := make([]messageDTO, 0, len(page.Messages))
	for _, m := range page.Messages {
		dtos = append(dtos, messageDTO{
			ID:             m.ID,
			ConversationID: m.ConversationID,
			SenderID:       m.SenderID,
			SenderUsername: m.SenderUsername,
			ClientMsgID:    m.ClientMsgID,
			Content:        m.Content,
			CreatedAt:      m.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string][]messageDTO{
		"messages": dtos,
	})
}

func toConversationDTO(c storage.Conversation) conversationDTO {
	return conversationDTO{
		ID:           c.ID,
		Type:         c.Type,
		Name:         c.Name,
		PeerUsername: c.PeerUsername,
		CreatedAt:    c.CreatedAt,
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return errors.New("malformed JSON payload")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorEnvelope{
		Error: errorBody{
			Code:    code,
			Message: message,
		},
	})
}
