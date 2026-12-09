package chat

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/storage"
)

type fakeMessageStore struct {
	nextID int64
	byKey  map[string]storage.Message
}

func newFakeMessageStore() *fakeMessageStore {
	return &fakeMessageStore{
		byKey: make(map[string]storage.Message),
	}
}

func (f *fakeMessageStore) CreateMessageIdempotent(_ context.Context, convID, senderID, clientMsgID uuid.UUID, content string) (storage.Message, bool, error) {
	key := convID.String() + ":" + senderID.String() + ":" + clientMsgID.String()
	if existing, ok := f.byKey[key]; ok {
		return existing, false, nil
	}
	f.nextID++
	msg := storage.Message{
		ID:             f.nextID,
		ConversationID: convID,
		SenderID:       senderID,
		SenderUsername: "alice",
		ClientMsgID:    clientMsgID,
		Content:        content,
		CreatedAt:      time.Now().UTC(),
	}
	f.byKey[key] = msg
	return msg, true, nil
}

func TestValidateTextMessage(t *testing.T) {
	validClientID := uuid.New()

	got, err := ValidateTextMessage(storage.GlobalChatID, validClientID, "  hello termix \n")
	if err != nil || got != "hello termix" {
		t.Fatalf("got (%q, %v), want (%q, nil)", got, err, "hello termix")
	}

	// Exact 2000 multi-byte runes should pass.
	maxContent := strings.Repeat("🚀", MaxMessageRunes)
	if _, err := ValidateTextMessage(storage.GlobalChatID, validClientID, maxContent); err != nil {
		t.Fatalf("2000-rune message failed: %v", err)
	}

	cases := []struct {
		name    string
		convID  uuid.UUID
		msgID   uuid.UUID
		content string
		wantErr error
	}{
		{"wrong conversation", uuid.New(), validClientID, "hi", ErrForbiddenConversation},
		{"nil client_msg_id", storage.GlobalChatID, uuid.Nil, "hi", ErrInvalidClientMsgID},
		{"empty", storage.GlobalChatID, validClientID, "   \t\n ", ErrEmptyMessage},
		{"too long", storage.GlobalChatID, validClientID, strings.Repeat("a", MaxMessageRunes+1), ErrMessageTooLong},
		{"invalid utf8", storage.GlobalChatID, validClientID, string([]byte{0xff, 0xfe}), ErrInvalidUTF8},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateTextMessage(tc.convID, tc.msgID, tc.content); !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestServiceSendMessageIdempotency(t *testing.T) {
	svc := NewService(newFakeMessageStore())
	ctx := context.Background()
	senderID := uuid.New()
	clientMsgID := uuid.New()

	first, err := svc.SendMessage(ctx, senderID, storage.GlobalChatID, clientMsgID, "hello world")
	if err != nil || !first.Created || first.Message.ID != 1 {
		t.Fatalf("first send = (%+v, %v), want Created=true ID=1", first, err)
	}

	retry, err := svc.SendMessage(ctx, senderID, storage.GlobalChatID, clientMsgID, "hello world")
	if err != nil || retry.Created || retry.Message.ID != 1 {
		t.Fatalf("retry send = (%+v, %v), want Created=false ID=1", retry, err)
	}
}
