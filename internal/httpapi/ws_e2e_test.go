package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/chat"
	"github.com/mayankdev-oss/termix/internal/realtime"
	"github.com/mayankdev-oss/termix/internal/storage"
)

type memMessageStore struct {
	mu      sync.Mutex
	nextID  int64
	names   map[uuid.UUID]string
	members map[uuid.UUID][]uuid.UUID
	byKey   map[string]storage.Message
}

func newMemMessageStore() *memMessageStore {
	return &memMessageStore{
		names:   make(map[uuid.UUID]string),
		members: make(map[uuid.UUID][]uuid.UUID),
		byKey:   make(map[string]storage.Message),
	}
}

func (m *memMessageStore) IsConversationMember(_ context.Context, convID, userID uuid.UUID) (bool, error) {
	if convID == storage.GlobalChatID {
		return true, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.members[convID] {
		if id == userID {
			return true, nil
		}
	}
	return false, nil
}

func (m *memMessageStore) ListConversationMemberIDs(_ context.Context, convID uuid.UUID) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]uuid.UUID(nil), m.members[convID]...), nil
}

func (m *memMessageStore) CreateMessageIdempotent(_ context.Context, convID, senderID, clientMsgID uuid.UUID, content string) (storage.Message, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := convID.String() + ":" + senderID.String() + ":" + clientMsgID.String()
	if existing, ok := m.byKey[key]; ok {
		return existing, false, nil
	}

	m.nextID++
	msg := storage.Message{
		ID:             m.nextID,
		ConversationID: convID,
		SenderID:       senderID,
		SenderUsername: m.names[senderID],
		ClientMsgID:    clientMsgID,
		Content:        content,
		CreatedAt:      time.Now().UTC(),
	}
	m.byKey[key] = msg
	return msg, true, nil
}

func dialWS(t *testing.T, serverURL, token string, headers http.Header) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/v1/ws"
	h := headers.Clone()
	if h == nil {
		h = make(http.Header)
	}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	return conn
}

func writeWSJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
}

func readWSFrame(t *testing.T, conn *websocket.Conn) wsEnvelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msgType, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read ws frame: %v", err)
	}
	if msgType != websocket.MessageText {
		t.Fatalf("unexpected frame type: %v", msgType)
	}
	var env wsEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("unmarshal frame %q: %v", string(data), err)
	}
	return env
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestWSUpgradeAuthAndOriginChecks(t *testing.T) {
	tm := newTestTokenManager(t)
	aliceID := uuid.New()
	token, _, _ := tm.IssueToken(aliceID, "alice")

	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	hub := realtime.NewHub()
	store := newMemMessageStore()
	wsHandler := NewWSHandler(hub, chat.NewService(store), WSConfig{
		AllowedOrigins: []string{"https://allowed.example.com"},
		Logger:         logger,
	})

	srv := httptest.NewServer(NewRouter(Dependencies{
		Auth:      &fakeAuthService{},
		History:   &fakeHistoryStore{},
		Tokens:    tm,
		WSHandler: wsHandler,
		Logger:    logger,
	}))
	defer srv.Close()

	// ?token= query param must be rejected with 401.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws?token="+token, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query token upgrade = (%v, %v), want 401", err, resp)
	}

	// Disallowed Origin header rejected with 403.
	badOrigin := http.Header{
		"Authorization": []string{"Bearer " + token},
		"Origin":        []string{"https://evil.example.com"},
	}
	_, resp, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws", &websocket.DialOptions{HTTPHeader: badOrigin})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed origin = (%v, %v), want 403", err, resp)
	}

	// Native CLI without Origin header succeeds with Authorization: Bearer.
	conn := dialWS(t, srv.URL, token, nil)
	_ = conn.Close(websocket.StatusNormalClosure, "bye")
	srv.Close()

	if strings.Contains(logBuf.String(), token) {
		t.Fatalf("Bearer token leaked into logs: %s", logBuf.String())
	}
}

func TestWSGlobalChatBroadcastAndDuplicateIdempotency(t *testing.T) {
	tm := newTestTokenManager(t)
	aliceID := uuid.New()
	bobID := uuid.New()
	aliceToken, _, _ := tm.IssueToken(aliceID, "alice")
	bobToken, _, _ := tm.IssueToken(bobID, "bob")

	store := newMemMessageStore()
	store.names[aliceID] = "alice"
	store.names[bobID] = "bob"

	hub := realtime.NewHub()
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	wsHandler := NewWSHandler(hub, chat.NewService(store), WSConfig{
		PingInterval: time.Minute,
		WriteTimeout: 2 * time.Second,
		Logger:       logger,
	})

	srv := httptest.NewServer(NewRouter(Dependencies{
		Auth:      &fakeAuthService{},
		History:   &fakeHistoryStore{},
		Tokens:    tm,
		WSHandler: wsHandler,
		Logger:    logger,
	}))
	defer srv.Close()

	aliceConn := dialWS(t, srv.URL, aliceToken, nil)
	defer func() { _ = aliceConn.CloseNow() }()

	// Subscribe Alice -> subscribed + presence.update(1).
	writeWSJSON(t, aliceConn, wsOutboundEnvelope{
		V:         1,
		Type:      "subscribe",
		RequestID: "sub-a",
		Payload:   wsSubscribePayload{ConversationID: storage.GlobalChatID},
	})
	subA := readWSFrame(t, aliceConn)
	if subA.Type != "subscribed" || subA.RequestID != "sub-a" {
		t.Fatalf("alice expected subscribed, got %+v", subA)
	}
	presA := readWSFrame(t, aliceConn)
	if presA.Type != "presence.update" {
		t.Fatalf("alice expected presence.update, got %+v", presA)
	}

	// Connect and subscribe Bob -> Bob gets subscribed + presence(2), Alice gets presence(2).
	bobConn := dialWS(t, srv.URL, bobToken, nil)
	defer func() { _ = bobConn.CloseNow() }()

	bobReadCtx, bobReadCancel := context.WithCancel(context.Background())
	defer bobReadCancel()
	bobFrames := make(chan wsEnvelope, 16)
	go func() {
		for {
			msgType, data, err := bobConn.Read(bobReadCtx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var env wsEnvelope
			if json.Unmarshal(data, &env) == nil {
				bobFrames <- env
			}
		}
	}()

	nextBobFrame := func() wsEnvelope {
		t.Helper()
		select {
		case env := <-bobFrames:
			return env
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for bob ws frame")
			return wsEnvelope{}
		}
	}

	writeWSJSON(t, bobConn, wsOutboundEnvelope{
		V:         1,
		Type:      "subscribe",
		RequestID: "sub-b",
		Payload:   wsSubscribePayload{ConversationID: storage.GlobalChatID},
	})
	if f := nextBobFrame(); f.Type != "subscribed" {
		t.Fatalf("bob expected subscribed, got %+v", f)
	}
	if f := nextBobFrame(); f.Type != "presence.update" {
		t.Fatalf("bob expected presence.update, got %+v", f)
	}
	if f := readWSFrame(t, aliceConn); f.Type != "presence.update" {
		t.Fatalf("alice expected presence.update(2), got %+v", f)
	}

	// Alice sends message.send -> receives message.ack, both receive message.created.
	clientMsgID := uuid.New()
	writeWSJSON(t, aliceConn, wsOutboundEnvelope{
		V:         1,
		Type:      "message.send",
		RequestID: "msg-1",
		Payload: wsMessageSendPayload{
			ConversationID: storage.GlobalChatID,
			ClientMsgID:    clientMsgID,
			Content:        "hello global chat",
		},
	})

	ack1 := readWSFrame(t, aliceConn)
	if ack1.Type != "message.ack" || ack1.RequestID != "msg-1" {
		t.Fatalf("alice expected message.ack, got %+v", ack1)
	}
	var ack1Payload wsMessageAckPayload
	if err := json.Unmarshal(ack1.Payload, &ack1Payload); err != nil || ack1Payload.MessageID != 1 {
		t.Fatalf("unexpected ack1 payload: %s (%v)", string(ack1.Payload), err)
	}

	aliceCreated := readWSFrame(t, aliceConn)
	bobCreated := nextBobFrame()
	if aliceCreated.Type != "message.created" || bobCreated.Type != "message.created" {
		t.Fatalf("expected message.created on both clients, got alice=%s bob=%s", aliceCreated.Type, bobCreated.Type)
	}

	var createdPayload wsMessageCreatedPayload
	if err := json.Unmarshal(bobCreated.Payload, &createdPayload); err != nil {
		t.Fatalf("decode bob created payload: %v", err)
	}
	if createdPayload.ID != 1 || createdPayload.SenderUsername != "alice" || createdPayload.Content != "hello global chat" {
		t.Fatalf("unexpected message.created payload: %+v", createdPayload)
	}

	// Retry duplicate client_msg_id -> Alice receives ack with same ID=1, Bob receives NOTHING.
	writeWSJSON(t, aliceConn, wsOutboundEnvelope{
		V:         1,
		Type:      "message.send",
		RequestID: "msg-1-retry",
		Payload: wsMessageSendPayload{
			ConversationID: storage.GlobalChatID,
			ClientMsgID:    clientMsgID,
			Content:        "hello global chat",
		},
	})
	ackRetry := readWSFrame(t, aliceConn)
	if ackRetry.Type != "message.ack" || ackRetry.RequestID != "msg-1-retry" {
		t.Fatalf("alice expected retry ack, got %+v", ackRetry)
	}
	var ackRetryPayload wsMessageAckPayload
	_ = json.Unmarshal(ackRetry.Payload, &ackRetryPayload)
	if ackRetryPayload.MessageID != 1 {
		t.Fatalf("retry MessageID = %d, want 1", ackRetryPayload.MessageID)
	}

	// Send invalid empty message -> Alice receives error event without disconnecting.
	writeWSJSON(t, aliceConn, wsOutboundEnvelope{
		V:         1,
		Type:      "message.send",
		RequestID: "bad-empty",
		Payload: wsMessageSendPayload{
			ConversationID: storage.GlobalChatID,
			ClientMsgID:    uuid.New(),
			Content:        "   ",
		},
	})
	errFrame := readWSFrame(t, aliceConn)
	if errFrame.Type != "error" || errFrame.RequestID != "bad-empty" {
		t.Fatalf("expected error event, got %+v", errFrame)
	}

	// Verify Bob received no duplicate message.created during retry/error.
	select {
	case unexpected := <-bobFrames:
		t.Fatalf("bob should not receive frame on duplicate retry or sender validation error, got %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}

	// Close Alice -> Bob receives presence.update with online_count=1.
	_ = aliceConn.Close(websocket.StatusNormalClosure, "bye")
	presDrop := nextBobFrame()
	if presDrop.Type != "presence.update" {
		t.Fatalf("bob expected presence.update on disconnect, got %+v", presDrop)
	}
	var dropPayload wsPresenceUpdatePayload
	_ = json.Unmarshal(presDrop.Payload, &dropPayload)
	if dropPayload.OnlineCount != 1 {
		t.Fatalf("OnlineCount after disconnect = %d, want 1", dropPayload.OnlineCount)
	}
}

func TestWSDirectMessageDeliveryAndAuthorization(t *testing.T) {
	tm := newTestTokenManager(t)
	aliceID := uuid.New()
	bobID := uuid.New()
	eveID := uuid.New()
	aliceToken, _, _ := tm.IssueToken(aliceID, "alice")
	bobToken, _, _ := tm.IssueToken(bobID, "bob")
	eveToken, _, _ := tm.IssueToken(eveID, "eve")

	dmID := uuid.New()
	store := newMemMessageStore()
	store.names[aliceID] = "alice"
	store.names[bobID] = "bob"
	store.names[eveID] = "eve"
	store.members[dmID] = []uuid.UUID{aliceID, bobID}

	hub := realtime.NewHub()
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	wsHandler := NewWSHandler(hub, chat.NewService(store), WSConfig{
		Members:      store,
		PingInterval: time.Minute,
		WriteTimeout: 2 * time.Second,
		Logger:       logger,
	})

	srv := httptest.NewServer(NewRouter(Dependencies{
		Auth:      &fakeAuthService{},
		History:   &fakeHistoryStore{},
		Tokens:    tm,
		WSHandler: wsHandler,
		Logger:    logger,
	}))
	defer srv.Close()

	aliceConn := dialWS(t, srv.URL, aliceToken, nil)
	defer func() { _ = aliceConn.CloseNow() }()
	bobConn := dialWS(t, srv.URL, bobToken, nil)
	defer func() { _ = bobConn.CloseNow() }()
	eveConn := dialWS(t, srv.URL, eveToken, nil)
	defer func() { _ = eveConn.CloseNow() }()

	// Alice, Bob, and Eve subscribe to Global Chat (Bob has NOT subscribed to dmID yet).
	for _, conn := range []*websocket.Conn{aliceConn, bobConn, eveConn} {
		writeWSJSON(t, conn, wsOutboundEnvelope{
			V:       1,
			Type:    "subscribe",
			Payload: wsSubscribePayload{ConversationID: storage.GlobalChatID},
		})
	}

	readUntil := func(conn *websocket.Conn, wantType string) wsEnvelope {
		t.Helper()
		for {
			f := readWSFrame(t, conn)
			if f.Type == wantType {
				return f
			}
		}
	}
	readUntil(aliceConn, "subscribed")
	readUntil(bobConn, "subscribed")
	readUntil(eveConn, "subscribed")

	// Alice sends a DM to Bob -> Alice gets ack + created, Bob receives DM even while on Global Chat!
	writeWSJSON(t, aliceConn, wsOutboundEnvelope{
		V:         1,
		Type:      "message.send",
		RequestID: "dm-1",
		Payload: wsMessageSendPayload{
			ConversationID: dmID,
			ClientMsgID:    uuid.New(),
			Content:        "hey bob in private",
		},
	})

	ack := readUntil(aliceConn, "message.ack")
	if ack.RequestID != "dm-1" {
		t.Fatalf("unexpected ack: %+v", ack)
	}
	aliceDM := readUntil(aliceConn, "message.created")
	bobDM := readUntil(bobConn, "message.created")

	var dmPayload wsMessageCreatedPayload
	if err := json.Unmarshal(bobDM.Payload, &dmPayload); err != nil {
		t.Fatalf("unmarshal bob DM: %v", err)
	}
	if dmPayload.ConversationID != dmID || dmPayload.Content != "hey bob in private" || aliceDM.Type != "message.created" {
		t.Fatalf("unexpected DM payload: %+v", dmPayload)
	}

	// Eve cannot subscribe to or send into Alice+Bob's DM.
	writeWSJSON(t, eveConn, wsOutboundEnvelope{
		V:         1,
		Type:      "subscribe",
		RequestID: "eve-sub",
		Payload:   wsSubscribePayload{ConversationID: dmID},
	})
	eveSubErr := readUntil(eveConn, "error")
	if eveSubErr.RequestID != "eve-sub" || !strings.Contains(string(eveSubErr.Payload), `"forbidden"`) {
		t.Fatalf("expected forbidden on Eve subscribe, got %+v (%s)", eveSubErr, string(eveSubErr.Payload))
	}

	writeWSJSON(t, eveConn, wsOutboundEnvelope{
		V:         1,
		Type:      "message.send",
		RequestID: "eve-send",
		Payload: wsMessageSendPayload{
			ConversationID: dmID,
			ClientMsgID:    uuid.New(),
			Content:        "intruder",
		},
	})
	eveSendErr := readUntil(eveConn, "error")
	if eveSendErr.RequestID != "eve-send" || !strings.Contains(string(eveSendErr.Payload), `"forbidden"`) {
		t.Fatalf("expected forbidden on Eve send, got %+v (%s)", eveSendErr, string(eveSendErr.Payload))
	}
}
