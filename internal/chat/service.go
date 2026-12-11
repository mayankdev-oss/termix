package chat

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/storage"
)

// MaxMessageRunes enforces the backend chat text length limit.
const MaxMessageRunes = 2000

var (
	// ErrForbiddenConversation indicates the user is not permitted in the target conversation.
	ErrForbiddenConversation = errors.New("not a member of conversation")
	// ErrInvalidClientMsgID indicates a missing or nil client_msg_id UUID.
	ErrInvalidClientMsgID = errors.New("client_msg_id must be a valid non-nil UUID")
	// ErrEmptyMessage indicates empty or whitespace-only text content.
	ErrEmptyMessage = errors.New("message content cannot be empty")
	// ErrMessageTooLong indicates trimmed text content exceeds MaxMessageRunes.
	ErrMessageTooLong = errors.New("message content exceeds 2000 characters")
	// ErrInvalidUTF8 indicates invalid UTF-8 bytes in message content.
	ErrInvalidUTF8 = errors.New("message content must be valid UTF-8")
)

// MessageStore defines membership checks and idempotent message persistence needed by Service.
type MessageStore interface {
	IsConversationMember(ctx context.Context, conversationID, userID uuid.UUID) (bool, error)
	CreateMessageIdempotent(ctx context.Context, conversationID, senderID, clientMsgID uuid.UUID, content string) (storage.Message, bool, error)
}

// SendResult returns the persisted message and whether it was newly created (false on retry).
type SendResult struct {
	Message storage.Message
	Created bool
}

// Service validates and persists text-only messages across Global Chat and authorized DMs.
type Service struct {
	store MessageStore
}

// NewService constructs a chat domain Service.
func NewService(store MessageStore) *Service {
	return &Service{store: store}
}

// ValidateTextMessage enforces non-nil conversation/client IDs, UTF-8 validity, and 1..2000 rune length.
func ValidateTextMessage(conversationID, clientMsgID uuid.UUID, rawContent string) (string, error) {
	if conversationID == uuid.Nil {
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

// SendMessage validates membership and text content, then persists the message idempotently.
func (s *Service) SendMessage(ctx context.Context, senderID, conversationID, clientMsgID uuid.UUID, rawContent string) (SendResult, error) {
	if senderID == uuid.Nil {
		return SendResult{}, errors.New("sender_id is required")
	}

	content, err := ValidateTextMessage(conversationID, clientMsgID, rawContent)
	if err != nil {
		return SendResult{}, err
	}

	allowed, err := s.store.IsConversationMember(ctx, conversationID, senderID)
	if err != nil {
		return SendResult{}, err
	}
	if !allowed {
		return SendResult{}, ErrForbiddenConversation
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
