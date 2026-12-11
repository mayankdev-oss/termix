package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openIntegrationRepo(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()

	dsn := os.Getenv("TERMIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TERMIX_TEST_DATABASE_URL not set; skipping Postgres integration test")
	}

	if err := RunMigrations(dsn); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, dsn, DefaultPoolOptions())
	if err != nil {
		t.Fatalf("connect test pool: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, "TRUNCATE TABLE messages, conversations, sessions, users RESTART IDENTITY CASCADE"); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}

	repo := NewRepository(pool)
	if _, err := repo.SeedGlobalChat(ctx); err != nil {
		t.Fatalf("seed global chat: %v", err)
	}

	return repo, pool
}

func TestIntegrationSeedGlobalChatIdempotent(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	conv1, err := repo.SeedGlobalChat(ctx)
	if err != nil {
		t.Fatalf("first seed: %v", err)
	}
	conv2, err := repo.SeedGlobalChat(ctx)
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}

	if conv1.ID != GlobalChatID || conv2.ID != GlobalChatID {
		t.Fatalf("unexpected GlobalChat IDs: %s, %s", conv1.ID, conv2.ID)
	}
	if conv2.Type != GlobalChatType || conv2.Name != GlobalChatName {
		t.Fatalf("unexpected GlobalChat metadata: %+v", conv2)
	}

	got, err := repo.GetGlobalChat(ctx)
	if err != nil {
		t.Fatalf("get global chat: %v", err)
	}
	if got.ID != GlobalChatID {
		t.Errorf("GetGlobalChat ID = %s, want %s", got.ID, GlobalChatID)
	}

	byID, err := repo.GetConversationByID(ctx, GlobalChatID)
	if err != nil {
		t.Fatalf("get conversation by id: %v", err)
	}
	if byID.Name != GlobalChatName {
		t.Errorf("GetConversationByID Name = %q, want %q", byID.Name, GlobalChatName)
	}
}

func TestIntegrationUserCRUDAndConstraints(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	created, err := repo.CreateUser(ctx, "alice_01", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if created.ID == uuid.Nil || created.Username != "alice_01" {
		t.Fatalf("unexpected created user: %+v", created)
	}

	byName, err := repo.GetUserByUsername(ctx, "alice_01")
	if err != nil {
		t.Fatalf("get user by username: %v", err)
	}
	if byName.ID != created.ID {
		t.Errorf("ID mismatch: %s != %s", byName.ID, created.ID)
	}

	byID, err := repo.GetUserByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("get user by id: %v", err)
	}
	if byID.Username != "alice_01" {
		t.Errorf("username mismatch: %q", byID.Username)
	}

	if _, err := repo.CreateUser(ctx, "alice_01", "$argon2id$other"); !errors.Is(err, ErrUsernameTaken) {
		t.Errorf("duplicate username error = %v, want ErrUsernameTaken", err)
	}

	if _, err := repo.CreateUser(ctx, "ab", "$argon2id$hash"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("short username error = %v, want ErrInvalidInput", err)
	}

	if _, err := repo.GetUserByUsername(ctx, "missing_user"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing user error = %v, want ErrNotFound", err)
	}
}

func TestIntegrationSessionRotationAndReuseDetection(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	user, err := repo.CreateUser(ctx, "bob", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	now := time.Now().UTC()
	sess1, err := repo.CreateSession(ctx, user.ID, "hash-token-1", now.Add(time.Hour))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	fetched, err := repo.GetSessionByTokenHash(ctx, "hash-token-1")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if fetched.ID != sess1.ID || fetched.RevokedAt != nil {
		t.Fatalf("unexpected session: %+v", fetched)
	}

	// Normal rotation revokes hash-token-1 and issues hash-token-2.
	sess2, err := repo.RotateSession(ctx, "hash-token-1", "hash-token-2", now.Add(2*time.Hour), now)
	if err != nil {
		t.Fatalf("rotate session: %v", err)
	}
	if sess2.RefreshTokenHash != "hash-token-2" || sess2.RevokedAt != nil {
		t.Fatalf("unexpected rotated session: %+v", sess2)
	}

	// Replaying hash-token-1 triggers reuse detection and revokes sess2.
	if _, err := repo.RotateSession(ctx, "hash-token-1", "hash-token-3", now.Add(3*time.Hour), now); !errors.Is(err, ErrRefreshTokenReused) {
		t.Fatalf("replay error = %v, want ErrRefreshTokenReused", err)
	}

	afterReuse, err := repo.GetSessionByTokenHash(ctx, "hash-token-2")
	if err != nil {
		t.Fatalf("get sess2 after reuse: %v", err)
	}
	if afterReuse.RevokedAt == nil {
		t.Fatal("expected sess2 to be revoked when old refresh token was reused")
	}

	// Expired session fails rotation.
	if _, err := repo.CreateSession(ctx, user.ID, "expired-hash", now.Add(-time.Minute)); err != nil {
		t.Fatalf("create expired session: %v", err)
	}
	if _, err := repo.RotateSession(ctx, "expired-hash", "fresh-hash", now.Add(time.Hour), now); !errors.Is(err, ErrRefreshTokenExpired) {
		t.Fatalf("expired rotation error = %v, want ErrRefreshTokenExpired", err)
	}

	// Logout revocation enforces user ownership.
	if _, err := repo.CreateSession(ctx, user.ID, "logout-hash", now.Add(time.Hour)); err != nil {
		t.Fatalf("create logout session: %v", err)
	}
	revokedOther, err := repo.RevokeSessionByTokenHashForUser(ctx, uuid.New(), "logout-hash")
	if err != nil || revokedOther {
		t.Fatalf("wrong user revoke = (%v, %v), want (false, nil)", revokedOther, err)
	}
	revokedOwner, err := repo.RevokeSessionByTokenHashForUser(ctx, user.ID, "logout-hash")
	if err != nil || !revokedOwner {
		t.Fatalf("owner revoke = (%v, %v), want (true, nil)", revokedOwner, err)
	}
}

func TestIntegrationRotateSessionConcurrentRace(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	user, err := repo.CreateUser(ctx, "racer", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	now := time.Now().UTC()
	if _, err := repo.CreateSession(ctx, user.ID, "race-token-0", now.Add(time.Hour)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = repo.RotateSession(ctx, "race-token-0", fmt.Sprintf("race-next-%d", idx), now.Add(2*time.Hour), now)
		}(i)
	}

	close(start)
	wg.Wait()

	var successes, reuses int
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrRefreshTokenReused):
			reuses++
		default:
			t.Fatalf("unexpected concurrent rotate error: %v", err)
		}
	}

	if successes != 1 || reuses != 1 {
		t.Fatalf("concurrent rotate results: successes=%d reuses=%d (errs=%v)", successes, reuses, errs)
	}
}

func TestIntegrationMessagesIdempotencyAndCursorPagination(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	alice, err := repo.CreateUser(ctx, "alice", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := repo.CreateUser(ctx, "bob", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	sharedClientID := uuid.New()
	m1, created, err := repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, sharedClientID, "msg-1")
	if err != nil || !created {
		t.Fatalf("create m1 = (%v, %v), want created=true", created, err)
	}
	if m1.SenderUsername != "alice" {
		t.Errorf("m1.SenderUsername = %q, want alice", m1.SenderUsername)
	}

	// Duplicate send by same sender with same client_msg_id must return original row with created=false.
	dup, createdDup, err := repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, sharedClientID, "msg-1")
	if err != nil {
		t.Fatalf("duplicate send error: %v", err)
	}
	if createdDup {
		t.Fatal("expected created=false on duplicate client_msg_id")
	}
	if dup.ID != m1.ID {
		t.Errorf("duplicate ID = %d, want %d", dup.ID, m1.ID)
	}

	// Different sender reusing the same client_msg_id succeeds independently.
	m2, createdBob, err := repo.CreateMessageIdempotent(ctx, GlobalChatID, bob.ID, sharedClientID, "msg-2")
	if err != nil || !createdBob {
		t.Fatalf("create m2 = (%v, %v), want created=true", createdBob, err)
	}

	var m3, m4, m5 Message
	m3, _, err = repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, uuid.New(), "msg-3")
	if err != nil {
		t.Fatalf("create m3: %v", err)
	}
	m4, _, err = repo.CreateMessageIdempotent(ctx, GlobalChatID, bob.ID, uuid.New(), "msg-4")
	if err != nil {
		t.Fatalf("create m4: %v", err)
	}
	m5, _, err = repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, uuid.New(), "msg-5")
	if err != nil {
		t.Fatalf("create m5: %v", err)
	}

	// Content length check constraint enforcement.
	if _, _, err := repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, uuid.New(), ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty content error = %v, want ErrInvalidInput", err)
	}
	if _, _, err := repo.CreateMessageIdempotent(ctx, GlobalChatID, alice.ID, uuid.New(), strings.Repeat("a", 2001)); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("oversize content error = %v, want ErrInvalidInput", err)
	}

	// Latest 2 -> [m4, m5], HasMore=true.
	latest, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, Limit: 2})
	if err != nil {
		t.Fatalf("list latest: %v", err)
	}
	if !latest.HasMore || len(latest.Messages) != 2 || latest.Messages[0].ID != m4.ID || latest.Messages[1].ID != m5.ID {
		t.Fatalf("unexpected latest page: %+v", latest)
	}

	// Scroll up before m4 -> [m2, m3], HasMore=true.
	before1, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, BeforeID: &m4.ID, Limit: 2})
	if err != nil {
		t.Fatalf("list before m4: %v", err)
	}
	if !before1.HasMore || len(before1.Messages) != 2 || before1.Messages[0].ID != m2.ID || before1.Messages[1].ID != m3.ID {
		t.Fatalf("unexpected before1 page: %+v", before1)
	}

	// Scroll up before m2 -> [m1], HasMore=false.
	before2, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, BeforeID: &m2.ID, Limit: 2})
	if err != nil {
		t.Fatalf("list before m2: %v", err)
	}
	if before2.HasMore || len(before2.Messages) != 1 || before2.Messages[0].ID != m1.ID {
		t.Fatalf("unexpected before2 page: %+v", before2)
	}

	// Reconnect sync after m2 -> [m3, m4], HasMore=true.
	after1, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, AfterID: &m2.ID, Limit: 2})
	if err != nil {
		t.Fatalf("list after m2: %v", err)
	}
	if !after1.HasMore || len(after1.Messages) != 2 || after1.Messages[0].ID != m3.ID || after1.Messages[1].ID != m4.ID {
		t.Fatalf("unexpected after1 page: %+v", after1)
	}

	// Reconnect sync after m4 -> [m5], HasMore=false.
	after2, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, AfterID: &m4.ID, Limit: 2})
	if err != nil {
		t.Fatalf("list after m4: %v", err)
	}
	if after2.HasMore || len(after2.Messages) != 1 || after2.Messages[0].ID != m5.ID {
		t.Fatalf("unexpected after2 page: %+v", after2)
	}
}

func TestIntegrationDMsConcurrencyMembershipAndIsolation(t *testing.T) {
	repo, _ := openIntegrationRepo(t)
	ctx := context.Background()

	alice, err := repo.CreateUser(ctx, "alice", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := repo.CreateUser(ctx, "bob", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	eve, err := repo.CreateUser(ctx, "eve", "$argon2id$hash")
	if err != nil {
		t.Fatalf("create eve: %v", err)
	}

	// Self-DM rejected, unknown user -> ErrNotFound.
	if _, err := repo.GetOrCreateDM(ctx, alice.ID, "alice"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("self-DM err = %v, want ErrInvalidInput", err)
	}
	if _, err := repo.GetOrCreateDM(ctx, alice.ID, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown DM err = %v, want ErrNotFound", err)
	}

	// Concurrent creation between Alice->Bob and Bob->Alice yields one identical DM conversation.
	start := make(chan struct{})
	var wg sync.WaitGroup
	convs := make([]Conversation, 2)
	errs := make([]error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		convs[0], errs[0] = repo.GetOrCreateDM(ctx, alice.ID, "bob")
	}()
	go func() {
		defer wg.Done()
		<-start
		convs[1], errs[1] = repo.GetOrCreateDM(ctx, bob.ID, "alice")
	}()
	close(start)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent GetOrCreateDM errors: %v, %v", errs[0], errs[1])
	}
	if convs[0].ID == uuid.Nil || convs[0].ID != convs[1].ID {
		t.Fatalf("expected identical DM conversation IDs, got %s and %s", convs[0].ID, convs[1].ID)
	}
	if convs[0].PeerUsername != "bob" || convs[1].PeerUsername != "alice" {
		t.Fatalf("unexpected peer usernames: %+v / %+v", convs[0], convs[1])
	}

	dmID := convs[0].ID
	if ok, err := repo.IsConversationMember(ctx, dmID, alice.ID); err != nil || !ok {
		t.Fatalf("alice member = (%v, %v), want true", ok, err)
	}
	if ok, err := repo.IsConversationMember(ctx, dmID, bob.ID); err != nil || !ok {
		t.Fatalf("bob member = (%v, %v), want true", ok, err)
	}
	if ok, err := repo.IsConversationMember(ctx, dmID, eve.ID); err != nil || ok {
		t.Fatalf("eve member = (%v, %v), want false", ok, err)
	}

	memberIDs, err := repo.ListConversationMemberIDs(ctx, dmID)
	if err != nil || len(memberIDs) != 2 {
		t.Fatalf("ListConversationMemberIDs = (%v, %v), want 2 members", memberIDs, err)
	}

	listAlice, err := repo.ListUserConversations(ctx, alice.ID)
	if err != nil || len(listAlice) != 2 || listAlice[0].ID != GlobalChatID || listAlice[1].ID != dmID {
		t.Fatalf("ListUserConversations(alice) = (%+v, %v)", listAlice, err)
	}

	// DM messages stay isolated from Global Chat.
	if _, created, err := repo.CreateMessageIdempotent(ctx, dmID, alice.ID, uuid.New(), "secret dm"); err != nil || !created {
		t.Fatalf("dm send = (%v, %v)", created, err)
	}
	dmPage, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: dmID, Limit: 50})
	if err != nil || len(dmPage.Messages) != 1 || dmPage.Messages[0].Content != "secret dm" {
		t.Fatalf("unexpected dm messages: (%+v, %v)", dmPage, err)
	}
	globalPage, err := repo.ListMessages(ctx, ListMessagesParams{ConversationID: GlobalChatID, Limit: 50})
	if err != nil || len(globalPage.Messages) != 0 {
		t.Fatalf("dm message leaked into Global Chat: %+v", globalPage)
	}
}
