package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestMapPGError(t *testing.T) {
	if err := mapPGError(nil); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if !errors.Is(mapPGError(pgx.ErrNoRows), ErrNotFound) {
		t.Fatal("expected ErrNoRows to map to ErrNotFound")
	}

	cases := []struct {
		name string
		err  *pgconn.PgError
		want error
	}{
		{
			name: "username unique violation",
			err:  &pgconn.PgError{Code: pgCodeUniqueViolation, ConstraintName: "users_username_key"},
			want: ErrUsernameTaken,
		},
		{
			name: "session hash unique violation",
			err:  &pgconn.PgError{Code: pgCodeUniqueViolation, ConstraintName: "sessions_refresh_token_hash_key"},
			want: ErrSessionTokenExists,
		},
		{
			name: "check constraint violation",
			err:  &pgconn.PgError{Code: pgCodeCheckViolation, ConstraintName: "chk_messages_content_len"},
			want: ErrInvalidInput,
		},
		{
			name: "foreign key violation",
			err:  &pgconn.PgError{Code: pgCodeForeignKeyViolation, ConstraintName: "messages_sender_id_fkey"},
			want: ErrInvalidInput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapPGError(tc.err); !errors.Is(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeLimit(t *testing.T) {
	if got := normalizeLimit(0); got != DefaultMessageLimit {
		t.Errorf("limit 0 -> %d, want %d", got, DefaultMessageLimit)
	}
	if got := normalizeLimit(-10); got != DefaultMessageLimit {
		t.Errorf("limit -10 -> %d, want %d", got, DefaultMessageLimit)
	}
	if got := normalizeLimit(25); got != 25 {
		t.Errorf("limit 25 -> %d, want 25", got)
	}
	if got := normalizeLimit(500); got != MaxMessageLimit {
		t.Errorf("limit 500 -> %d, want %d", got, MaxMessageLimit)
	}
}

func TestBuildMessagePage(t *testing.T) {
	// Descending query results (limit=2, fetched 3 rows) should trim and reverse to ascending.
	descRows := []Message{{ID: 5}, {ID: 4}, {ID: 3}}
	page := buildMessagePage(descRows, 2, true)
	if !page.HasMore {
		t.Fatal("expected HasMore=true")
	}
	if len(page.Messages) != 2 || page.Messages[0].ID != 4 || page.Messages[1].ID != 5 {
		t.Fatalf("unexpected ascending page: %+v", page.Messages)
	}

	// Ascending query results (after_id) should preserve order and detect end of stream.
	ascRows := []Message{{ID: 6}, {ID: 7}}
	afterPage := buildMessagePage(ascRows, 2, false)
	if afterPage.HasMore {
		t.Fatal("expected HasMore=false")
	}
	if len(afterPage.Messages) != 2 || afterPage.Messages[0].ID != 6 || afterPage.Messages[1].ID != 7 {
		t.Fatalf("unexpected after page: %+v", afterPage.Messages)
	}
}

func TestRepositoryInputValidation(t *testing.T) {
	repo := &Repository{}
	ctx := context.Background()

	_, _, err := repo.CreateMessageIdempotent(ctx, uuid.Nil, uuid.New(), uuid.New(), "hi")
	if !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for nil conversationID, got %v", err)
	}

	before := int64(10)
	after := int64(5)
	_, err = repo.ListMessages(ctx, ListMessagesParams{
		ConversationID: GlobalChatID,
		BeforeID:       &before,
		AfterID:        &after,
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for mutually exclusive cursors, got %v", err)
	}

	if _, err := repo.GetOrCreateDM(ctx, uuid.Nil, "bob"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for nil requester, got %v", err)
	}
	ok, err := repo.IsConversationMember(ctx, GlobalChatID, uuid.New())
	if err != nil || !ok {
		t.Errorf("GlobalChat membership = (%v, %v), want (true, nil)", ok, err)
	}

	a := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	b := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	low1, high1 := orderUUIDPair(a, b)
	low2, high2 := orderUUIDPair(b, a)
	if low1 != a || high1 != b || low2 != a || high2 != b || bytes.Compare(low1[:], high1[:]) >= 0 {
		t.Fatalf("orderUUIDPair failed symmetry: (%s,%s) (%s,%s)", low1, high1, low2, high2)
	}
}
