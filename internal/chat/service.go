package chat

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/storage"
)

// MaxMessageRunes enforces the backend Global Chat text length limit.
const MaxMessageRunes = 2000

var (
	// ErrForbiddenConversation indicates a target conversation other than Global Chat.
	ErrForbiddenConversation = errors.New("only Global Chat is supported")
	// ErrInvalidClientMsgID indicates a missing or nil client_msg_id UUID.
	ErrInvalidClientMsgID = errors.New("client_msg_id must be a valid non-nil UUID")
	// ErrEmptyMessage indicates empty or whitespace-only text content.
	ErrEmptyMessage = errors.New("message content cannot be empty")
	// ErrMessageTooLong indicates trimmed text content exceeds MaxMessageRunes.
	ErrMessageTooLong = errors.New("message content exceeds 2000 characters")
	// ErrInvalidUTF8 indicates invalid UTF-8 bytes in message content.
	ErrInvalidUTF8 = errors.New("message content must be valid UTF-8")
)

// MessageStore defines idempotent message persistence operations needed by Service.
type MessageStore interface {
	CreateMessageIdempotent(ctx context.Context, conversationID, senderID, clientMsgID uuid.UUID, content string) (storage.Message, bool, error)
}

// SendResult returns the persisted message and whether it was newly created (false on retry).
type SendResult struct {
	Message storage.Message
	Created bool
}

// Service validates and persists text-only Global Chat messages.
type Service struct {
	store MessageStore
}

// NewService constructs a Global Chat domain Service.
func NewService(store MessageStore) *Service {
	return &Service{store: store}
}

// ValidateTextMessage enforces Global Chat scope, non-nil client_msg_id, UTF-8 validity, and 1..2000 rune length.
func ValidateTextMessage(conversationID, clientMsgID uuid.UUID, rawContent string) (string, error) {
	if conversationID != storage.GlobalChatID {
		return "", ErrForbiddenConversation
	}
	if clientMsgID == uuid.Nil {
		return "", ErrInvalidClientMsgID
	}
	if !utf8.ValidString(rawContent) {
		return "", ErrInvalidUTF8
	}

	trimmed := strings.TrimSpace(rawContent)
	if trimmed == "" {
		return "", ErrEmptyMessage
	}
	if utf8.RuneCountInString(trimmed) > MaxMessageRunes {
		return "", ErrMessageTooLong
	}
	return trimmed, nil
}

// SendMessage validates a text message and stores it idempotently.
func (s *Service) SendMessage(ctx context.Context, senderID, conversationID, clientMsgID uuid.UUID, rawContent string) (SendResult, error) {
	if senderID == uuid.Nil {
		return SendResult{}, errors.New("sender_id is required")
	}

	content, err := ValidateTextMessage(conversationID, clientMsgID, rawContent)
	if err != nil {
		return SendResult{}, err
	}

	msg, created, err := s.store.CreateMessageIdempotent(ctx, conversationID, senderID, clientMsgID, content)
	if err != nil {
		return SendResult{}, err
	}
	return SendResult{
		Message: msg,
		Created: created,
	}, nil
}
