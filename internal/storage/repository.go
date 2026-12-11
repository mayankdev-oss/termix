package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mayankdev-oss/termix/internal/storage/db"
)

const (
	// GlobalChatType is the conversation type for v0.1.0 Global Chat.
	GlobalChatType = "global"
	// DMChatType is the conversation type for 1-to-1 direct messages.
	DMChatType = "dm"
	// GlobalChatName is the display name for the seeded Global Chat conversation.
	GlobalChatName = "Global Chat"

	// DefaultMessageLimit is used when ListMessagesParams.Limit is unset.
	DefaultMessageLimit = 50
	// MaxMessageLimit caps page sizes for cursor-based message queries.
	MaxMessageLimit = 100
)

// GlobalChatID is the deterministic UUID for the seeded Global Chat conversation.
var GlobalChatID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// User represents a persisted user account.
type User struct {
	ID           uuid.UUID
	Username     string
	PasswordHash string
	CreatedAt    time.Time
}

// Session represents a persisted refresh-token session.
type Session struct {
	ID               uuid.UUID
	UserID           uuid.UUID
	RefreshTokenHash string
	ExpiresAt        time.Time
	RevokedAt        *time.Time
	CreatedAt        time.Time
}

// Conversation represents a chat conversation (Global Chat or 1-to-1 DM).
type Conversation struct {
	ID           uuid.UUID
	Type         string
	Name         string
	PeerUserID   *uuid.UUID
	PeerUsername string
	CreatedAt    time.Time
}

// Message represents a persisted chat message enriched with sender username.
type Message struct {
	ID             int64
	ConversationID uuid.UUID
	SenderID       uuid.UUID
	SenderUsername string
	ClientMsgID    uuid.UUID
	Content        string
	CreatedAt      time.Time
}

// ListMessagesParams controls cursor-based message pagination.
type ListMessagesParams struct {
	ConversationID uuid.UUID
	BeforeID       *int64
	AfterID        *int64
	Limit          int
}

// MessagePage holds ascending-ordered messages and whether another page exists.
type MessagePage struct {
	Messages []Message
	HasMore  bool
}

// Repository provides high-level PostgreSQL persistence operations over pgxpool and sqlc.
type Repository struct {
	pool    *pgxpool.Pool
	queries *db.Queries
}

// NewRepository constructs a Repository backed by pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: db.New(pool),
	}
}

// SeedGlobalChat idempotently ensures the Global Chat conversation exists.
func (r *Repository) SeedGlobalChat(ctx context.Context) (Conversation, error) {
	row, err := r.queries.EnsureConversation(ctx, db.EnsureConversationParams{
		ID:   GlobalChatID,
		Type: GlobalChatType,
		Name: GlobalChatName,
	})
	if err != nil {
		return Conversation{}, fmt.Errorf("seed global chat: %w", mapPGError(err))
	}
	return conversationFromDB(row), nil
}

// GetGlobalChat returns the seeded Global Chat conversation.
func (r *Repository) GetGlobalChat(ctx context.Context) (Conversation, error) {
	row, err := r.queries.GetGlobalConversation(ctx)
	if err != nil {
		return Conversation{}, mapPGError(err)
	}
	return conversationFromDB(row), nil
}

// GetConversationByID returns a conversation by UUID.
func (r *Repository) GetConversationByID(ctx context.Context, id uuid.UUID) (Conversation, error) {
	row, err := r.queries.GetConversationByID(ctx, id)
	if err != nil {
		return Conversation{}, mapPGError(err)
	}
	return conversationFromDB(row), nil
}

// GetOrCreateDM atomically resolves or creates the 1-to-1 DM conversation between requesterID and targetUsername.
func (r *Repository) GetOrCreateDM(ctx context.Context, requesterID uuid.UUID, targetUsername string) (Conversation, error) {
	if requesterID == uuid.Nil || targetUsername == "" {
		return Conversation{}, fmt.Errorf("%w: requester_id and target username are required", ErrInvalidInput)
	}

	target, err := r.GetUserByUsername(ctx, targetUsername)
	if err != nil {
		return Conversation{}, err
	}
	if target.ID == requesterID {
		return Conversation{}, fmt.Errorf("%w: cannot start a direct message with yourself", ErrInvalidInput)
	}

	lowID, highID := orderUUIDPair(requesterID, target.ID)
	existing, err := r.queries.GetDMConversationByPair(ctx, db.GetDMConversationByPairParams{
		UserLowID:  lowID,
		UserHighID: highID,
	})
	if err == nil {
		return dmConversationFromDB(existing, target.ID, target.Username), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Conversation{}, mapPGError(err)
	}

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Conversation{}, fmt.Errorf("begin dm tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	qtx := r.queries.WithTx(tx)
	convID := uuid.New()
	conv, err := qtx.EnsureConversation(ctx, db.EnsureConversationParams{
		ID:   convID,
		Type: DMChatType,
		Name: DMChatType,
	})
	if err != nil {
		return Conversation{}, mapPGError(err)
	}

	inserted, err := qtx.InsertDMPair(ctx, db.InsertDMPairParams{
		UserLowID:      lowID,
		UserHighID:     highID,
		ConversationID: conv.ID,
	})
	if err != nil {
		return Conversation{}, mapPGError(err)
	}
	if inserted == 0 {
		// Lost concurrent creation race; roll back orphan conversation and read committed pair.
		_ = tx.Rollback(ctx)
		winner, err := r.queries.GetDMConversationByPair(ctx, db.GetDMConversationByPairParams{
			UserLowID:  lowID,
			UserHighID: highID,
		})
		if err != nil {
			return Conversation{}, mapPGError(err)
		}
		return dmConversationFromDB(winner, target.ID, target.Username), nil
	}

	for _, memberID := range []uuid.UUID{requesterID, target.ID} {
		if err := qtx.AddConversationMember(ctx, db.AddConversationMemberParams{
			ConversationID: conv.ID,
			UserID:         memberID,
		}); err != nil {
			return Conversation{}, mapPGError(err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return Conversation{}, fmt.Errorf("commit dm tx: %w", err)
	}
	return dmConversationFromDB(conv, target.ID, target.Username), nil
}

// IsConversationMember reports whether userID can read/write conversationID.
func (r *Repository) IsConversationMember(ctx context.Context, conversationID, userID uuid.UUID) (bool, error) {
	if conversationID == uuid.Nil || userID == uuid.Nil {
		return false, nil
	}
	if conversationID == GlobalChatID {
		return true, nil
	}
	ok, err := r.queries.IsConversationMember(ctx, db.IsConversationMemberParams{
		ConversationID: conversationID,
		UserID:         userID,
	})
	if err != nil {
		return false, mapPGError(err)
	}
	return ok, nil
}

// ListConversationMemberIDs returns user IDs belonging to conversationID.
func (r *Repository) ListConversationMemberIDs(ctx context.Context, conversationID uuid.UUID) ([]uuid.UUID, error) {
	if conversationID == uuid.Nil {
		return nil, fmt.Errorf("%w: conversation_id is required", ErrInvalidInput)
	}
	ids, err := r.queries.ListConversationMemberIDs(ctx, conversationID)
	if err != nil {
		return nil, mapPGError(err)
	}
	return ids, nil
}

// ListUserConversations returns Global Chat followed by all DM conversations userID belongs to.
func (r *Repository) ListUserConversations(ctx context.Context, userID uuid.UUID) ([]Conversation, error) {
	if userID == uuid.Nil {
		return nil, fmt.Errorf("%w: user_id is required", ErrInvalidInput)
	}
	global, err := r.GetGlobalChat(ctx)
	if err != nil {
		return nil, err
	}
	dms, err := r.queries.ListUserDMConversations(ctx, userID)
	if err != nil {
		return nil, mapPGError(err)
	}
	out := make([]Conversation, 0, 1+len(dms))
	out = append(out, global)
	for _, dm := range dms {
		peerID := dm.PeerUserID
		out = append(out, Conversation{
			ID:           dm.ID,
			Type:         dm.Type,
			Name:         "@" + dm.PeerUsername,
			PeerUserID:   &peerID,
			PeerUsername: dm.PeerUsername,
			CreatedAt:    dm.CreatedAt,
		})
	}
	return out, nil
}

func orderUUIDPair(a, b uuid.UUID) (uuid.UUID, uuid.UUID) {
	if bytes.Compare(a[:], b[:]) <= 0 {
		return a, b
	}
	return b, a
}

func dmConversationFromDB(c db.Conversation, peerID uuid.UUID, peerUsername string) Conversation {
	peer := peerID
	return Conversation{
		ID:           c.ID,
		Type:         c.Type,
		Name:         "@" + peerUsername,
		PeerUserID:   &peer,
		PeerUsername: peerUsername,
		CreatedAt:    c.CreatedAt,
	}
}

// CreateUser inserts a new user account with a pre-hashed password.
func (r *Repository) CreateUser(ctx context.Context, username, passwordHash string) (User, error) {
	row, err := r.queries.CreateUser(ctx, db.CreateUserParams{
		Username:     username,
		PasswordHash: passwordHash,
	})
	if err != nil {
		return User{}, mapPGError(err)
	}
	return userFromDB(row), nil
}

// GetUserByUsername fetches a user by unique username.
func (r *Repository) GetUserByUsername(ctx context.Context, username string) (User, error) {
	row, err := r.queries.GetUserByUsername(ctx, username)
	if err != nil {
		return User{}, mapPGError(err)
	}
	return userFromDB(row), nil
}

// GetUserByID fetches a user by primary key UUID.
func (r *Repository) GetUserByID(ctx context.Context, id uuid.UUID) (User, error) {
	row, err := r.queries.GetUserByID(ctx, id)
	if err != nil {
		return User{}, mapPGError(err)
	}
	return userFromDB(row), nil
}

// CreateSession persists a new refresh-token session row.
func (r *Repository) CreateSession(ctx context.Context, userID uuid.UUID, refreshTokenHash string, expiresAt time.Time) (Session, error) {
	row, err := r.queries.CreateSession(ctx, db.CreateSessionParams{
		UserID:           userID,
		RefreshTokenHash: refreshTokenHash,
		ExpiresAt:        expiresAt.UTC(),
	})
	if err != nil {
		return Session{}, mapPGError(err)
	}
	return sessionFromDB(row), nil
}

// GetSessionByTokenHash retrieves a session by its hashed refresh token.
func (r *Repository) GetSessionByTokenHash(ctx context.Context, refreshTokenHash string) (Session, error) {
	row, err := r.queries.GetSessionByTokenHash(ctx, refreshTokenHash)
	if err != nil {
		return Session{}, mapPGError(err)
	}
	return sessionFromDB(row), nil
}

// RevokeSessionByTokenHashForUser marks a specific active session revoked for userID.
func (r *Repository) RevokeSessionByTokenHashForUser(ctx context.Context, userID uuid.UUID, refreshTokenHash string) (bool, error) {
	rows, err := r.queries.RevokeSessionByTokenHashForUser(ctx, db.RevokeSessionByTokenHashForUserParams{
		RefreshTokenHash: refreshTokenHash,
		UserID:           userID,
	})
	if err != nil {
		return false, mapPGError(err)
	}
	return rows > 0, nil
}

// RevokeAllUserSessions revokes all active sessions belonging to userID.
func (r *Repository) RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) error {
	return mapPGError(r.queries.RevokeAllUserSessions(ctx, userID))
}

// RotateSession atomically exchanges oldTokenHash for newTokenHash and detects replay of revoked tokens.
func (r *Repository) RotateSession(ctx context.Context, oldTokenHash, newTokenHash string, newExpiresAt time.Time, now time.Time) (Session, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Session{}, fmt.Errorf("begin rotate tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	qtx := r.queries.WithTx(tx)
	existing, err := qtx.GetSessionByTokenHash(ctx, oldTokenHash)
	if err != nil {
		return Session{}, mapPGError(err)
	}

	if existing.RevokedAt != nil {
		if err := qtx.RevokeAllUserSessions(ctx, existing.UserID); err != nil {
			return Session{}, fmt.Errorf("revoke user sessions on reuse: %w", mapPGError(err))
		}
		if err := tx.Commit(ctx); err != nil {
			return Session{}, fmt.Errorf("commit reuse revocation: %w", err)
		}
		return Session{}, ErrRefreshTokenReused
	}

	if !existing.ExpiresAt.After(now) {
		return Session{}, ErrRefreshTokenExpired
	}

	revokedRows, err := qtx.RevokeSessionByID(ctx, existing.ID)
	if err != nil {
		return Session{}, mapPGError(err)
	}
	if revokedRows == 0 {
		// Another concurrent transaction rotated this session first; treat replay as token reuse.
		if err := qtx.RevokeAllUserSessions(ctx, existing.UserID); err != nil {
			return Session{}, fmt.Errorf("revoke user sessions on race reuse: %w", mapPGError(err))
		}
		if err := tx.Commit(ctx); err != nil {
			return Session{}, fmt.Errorf("commit race reuse revocation: %w", err)
		}
		return Session{}, ErrRefreshTokenReused
	}

	next, err := qtx.CreateSession(ctx, db.CreateSessionParams{
		UserID:           existing.UserID,
		RefreshTokenHash: newTokenHash,
		ExpiresAt:        newExpiresAt.UTC(),
	})
	if err != nil {
		return Session{}, mapPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Session{}, fmt.Errorf("commit rotate tx: %w", err)
	}
	return sessionFromDB(next), nil
}

// CreateMessageIdempotent persists a message once per (conversation_id, sender_id, client_msg_id).
// The boolean return value is true when a new row was inserted, or false when an existing row matched.
func (r *Repository) CreateMessageIdempotent(ctx context.Context, conversationID, senderID, clientMsgID uuid.UUID, content string) (Message, bool, error) {
	if conversationID == uuid.Nil || senderID == uuid.Nil || clientMsgID == uuid.Nil {
		return Message{}, false, fmt.Errorf("%w: conversation_id, sender_id, and client_msg_id must be non-nil", ErrInvalidInput)
	}

	inserted, err := r.queries.InsertMessage(ctx, db.InsertMessageParams{
		ConversationID: conversationID,
		SenderID:       senderID,
		ClientMsgID:    clientMsgID,
		Content:        content,
	})
	created := true
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return Message{}, false, mapPGError(err)
		}
		created = false
	}

	row, err := r.queries.GetMessageByClientID(ctx, db.GetMessageByClientIDParams{
		ConversationID: conversationID,
		SenderID:       senderID,
		ClientMsgID:    clientMsgID,
	})
	if err != nil {
		return Message{}, false, mapPGError(err)
	}
	_ = inserted
	return messageFromRow(row.ID, row.ConversationID, row.SenderID, row.SenderUsername, row.ClientMsgID, row.Content, row.CreatedAt), created, nil
}

// ListMessages returns cursor-paginated messages ordered ascending by ID.
func (r *Repository) ListMessages(ctx context.Context, params ListMessagesParams) (MessagePage, error) {
	if params.ConversationID == uuid.Nil {
		return MessagePage{}, fmt.Errorf("%w: conversation_id is required", ErrInvalidInput)
	}
	if params.BeforeID != nil && params.AfterID != nil {
		return MessagePage{}, fmt.Errorf("%w: before_id and after_id are mutually exclusive", ErrInvalidInput)
	}

	limit := normalizeLimit(params.Limit)
	queryLimit := int32(limit + 1)

	var msgs []Message
	switch {
	case params.BeforeID != nil:
		rows, err := r.queries.ListMessagesBefore(ctx, db.ListMessagesBeforeParams{
			ConversationID: params.ConversationID,
			ID:             *params.BeforeID,
			Limit:          queryLimit,
		})
		if err != nil {
			return MessagePage{}, mapPGError(err)
		}
		msgs = make([]Message, 0, len(rows))
		for _, row := range rows {
			msgs = append(msgs, messageFromRow(row.ID, row.ConversationID, row.SenderID, row.SenderUsername, row.ClientMsgID, row.Content, row.CreatedAt))
		}
	case params.AfterID != nil:
		rows, err := r.queries.ListMessagesAfter(ctx, db.ListMessagesAfterParams{
			ConversationID: params.ConversationID,
			ID:             *params.AfterID,
			Limit:          queryLimit,
		})
		if err != nil {
			return MessagePage{}, mapPGError(err)
		}
		msgs = make([]Message, 0, len(rows))
		for _, row := range rows {
			msgs = append(msgs, messageFromRow(row.ID, row.ConversationID, row.SenderID, row.SenderUsername, row.ClientMsgID, row.Content, row.CreatedAt))
		}
	default:
		rows, err := r.queries.ListLatestMessages(ctx, db.ListLatestMessagesParams{
			ConversationID: params.ConversationID,
			Limit:          queryLimit,
		})
		if err != nil {
			return MessagePage{}, mapPGError(err)
		}
		msgs = make([]Message, 0, len(rows))
		for _, row := range rows {
			msgs = append(msgs, messageFromRow(row.ID, row.ConversationID, row.SenderID, row.SenderUsername, row.ClientMsgID, row.Content, row.CreatedAt))
		}
	}

	reverse := params.AfterID == nil
	return buildMessagePage(msgs, limit, reverse), nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultMessageLimit
	}
	if limit > MaxMessageLimit {
		return MaxMessageLimit
	}
	return limit
}

func buildMessagePage(msgs []Message, limit int, reverse bool) MessagePage {
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	if reverse {
		slices.Reverse(msgs)
	}
	return MessagePage{
		Messages: msgs,
		HasMore:  hasMore,
	}
}

func userFromDB(u db.User) User {
	return User{
		ID:           u.ID,
		Username:     u.Username,
		PasswordHash: u.PasswordHash,
		CreatedAt:    u.CreatedAt,
	}
}

func sessionFromDB(s db.Session) Session {
	return Session{
		ID:               s.ID,
		UserID:           s.UserID,
		RefreshTokenHash: s.RefreshTokenHash,
		ExpiresAt:        s.ExpiresAt,
		RevokedAt:        s.RevokedAt,
		CreatedAt:        s.CreatedAt,
	}
}

func conversationFromDB(c db.Conversation) Conversation {
	return Conversation{
		ID:        c.ID,
		Type:      c.Type,
		Name:      c.Name,
		CreatedAt: c.CreatedAt,
	}
}

func messageFromRow(id int64, convID, senderID uuid.UUID, senderUsername string, clientMsgID uuid.UUID, content string, createdAt time.Time) Message {
	return Message{
		ID:             id,
		ConversationID: convID,
		SenderID:       senderID,
		SenderUsername: senderUsername,
		ClientMsgID:    clientMsgID,
		Content:        content,
		CreatedAt:      createdAt,
	}
}
