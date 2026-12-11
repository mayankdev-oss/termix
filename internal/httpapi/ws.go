package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/internal/chat"
	"github.com/mayankdev-oss/termix/internal/realtime"
	"github.com/mayankdev-oss/termix/internal/storage"
)

const (
	wsProtocolVersion = 1
	wsMaxReadBytes    = 4096
)

// ChatSender defines chat send operations needed by WSHandler.
type ChatSender interface {
	SendMessage(ctx context.Context, senderID, conversationID, clientMsgID uuid.UUID, rawContent string) (chat.SendResult, error)
}

// MembershipStore checks conversation membership and resolves DM recipients for live delivery.
type MembershipStore interface {
	IsConversationMember(ctx context.Context, conversationID, userID uuid.UUID) (bool, error)
	ListConversationMemberIDs(ctx context.Context, conversationID uuid.UUID) ([]uuid.UUID, error)
}

// WSConfig tunes WebSocket upgrade, keepalive, membership checks, and buffering behavior.
type WSConfig struct {
	Members        MembershipStore
	AllowedOrigins []string
	SendBuffer     int
	PingInterval   time.Duration
	WriteTimeout   time.Duration
	Logger         *slog.Logger
}

// WSHandler upgrades authenticated HTTP requests to WebSocket connections and dispatches WS v1 events.
type WSHandler struct {
	hub            *realtime.Hub
	chat           ChatSender
	members        MembershipStore
	originPatterns []string
	sendBuffer     int
	pingInterval   time.Duration
	writeTimeout   time.Duration
	logger         *slog.Logger
}

// NewWSHandler constructs a WSHandler configured for Global Chat and DM WS v1.
func NewWSHandler(hub *realtime.Hub, chatSvc ChatSender, cfg WSConfig) *WSHandler {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	sendBuffer := cfg.SendBuffer
	if sendBuffer <= 0 {
		sendBuffer = realtime.DefaultSendBuffer
	}
	pingInterval := cfg.PingInterval
	if pingInterval <= 0 {
		pingInterval = realtime.DefaultPingInterval
	}
	writeTimeout := cfg.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = realtime.DefaultWriteTimeout
	}

	return &WSHandler{
		hub:            hub,
		chat:           chatSvc,
		members:        cfg.Members,
		originPatterns: originPatternsFromURLs(cfg.AllowedOrigins),
		sendBuffer:     sendBuffer,
		pingInterval:   pingInterval,
		writeTimeout:   writeTimeout,
		logger:         logger,
	}
}

type wsEnvelope struct {
	V         int             `json:"v"`
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

type wsOutboundEnvelope struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	RequestID string `json:"request_id,omitempty"`
	Payload   any    `json:"payload"`
}

type wsSubscribePayload struct {
	ConversationID uuid.UUID `json:"conversation_id"`
}

type wsMessageSendPayload struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	Content        string    `json:"content"`
}

type wsSubscribedPayload struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	OnlineCount    int       `json:"online_count"`
}

type wsPresenceUpdatePayload struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	OnlineCount    int       `json:"online_count"`
}

type wsMessageAckPayload struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	MessageID      int64     `json:"message_id"`
	CreatedAt      time.Time `json:"created_at"`
}

type wsMessageCreatedPayload struct {
	ID             int64     `json:"id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	SenderID       uuid.UUID `json:"sender_id"`
	SenderUsername string    `json:"sender_username"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

type wsErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type coderFrameConn struct {
	conn *websocket.Conn
}

func (c *coderFrameConn) WriteText(ctx context.Context, data []byte) error {
	return c.conn.Write(ctx, websocket.MessageText, data)
}

func (c *coderFrameConn) Ping(ctx context.Context) error {
	return c.conn.Ping(ctx)
}

func (c *coderFrameConn) CloseSlow() error {
	return c.conn.CloseNow()
}

// ServeHTTP handles GET /v1/ws upgrades for authenticated principals.
func (h *WSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var opts *websocket.AcceptOptions
	if len(h.originPatterns) > 0 {
		opts = &websocket.AcceptOptions{OriginPatterns: h.originPatterns}
	}

	conn, err := websocket.Accept(w, r, opts)
	if err != nil {
		h.logger.Warn("ws_accept_failed", slog.String("error", err.Error()))
		return
	}
	conn.SetReadLimit(wsMaxReadBytes)

	connCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	client := realtime.NewClient(principal.UserID, principal.Username, &coderFrameConn{conn: conn}, h.sendBuffer)
	h.hub.Register(client)

	var pumpWG sync.WaitGroup
	pumpWG.Add(1)
	go func() {
		defer pumpWG.Done()
		defer cancel()
		_ = realtime.WritePump(connCtx, &coderFrameConn{conn: conn}, client, h.pingInterval, h.writeTimeout)
	}()

	defer func() {
		cancel()
		drops := h.hub.Unregister(client)
		pumpWG.Wait()
		_ = conn.CloseNow()
		for _, drop := range drops {
			if drop.ConversationID == storage.GlobalChatID {
				h.broadcastPresence(drop.ConversationID, drop.OnlineCount)
			}
		}
	}()

	subscribed := false
	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			_ = conn.Close(websocket.StatusUnsupportedData, "text frames only")
			return
		}

		if !h.handleFrame(connCtx, client, data, &subscribed) {
			return
		}
	}
}

func (h *WSHandler) handleFrame(ctx context.Context, client *realtime.Client, data []byte, subscribed *bool) bool {
	var env wsEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		h.sendError(client, "", "invalid_payload", "malformed JSON frame")
		return true
	}
	if env.V != wsProtocolVersion {
		h.sendError(client, env.RequestID, "invalid_payload", "unsupported protocol version")
		return true
	}

	switch env.Type {
	case "subscribe":
		h.handleSubscribe(ctx, client, env, subscribed)
	case "message.send":
		h.handleMessageSend(ctx, client, env, *subscribed)
	default:
		h.sendError(client, env.RequestID, "invalid_payload", "unknown event type")
	}
	return true
}

func (h *WSHandler) handleSubscribe(ctx context.Context, client *realtime.Client, env wsEnvelope, subscribed *bool) {
	var p wsSubscribePayload
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.ConversationID == uuid.Nil {
		h.sendError(client, env.RequestID, "invalid_payload", "invalid subscribe payload")
		return
	}

	allowed, err := h.isMember(ctx, p.ConversationID, client.UserID)
	if err != nil {
		h.logger.Error("ws_subscribe_auth_failed", slog.String("error", err.Error()))
		h.sendError(client, env.RequestID, "internal_error", "failed to authorize subscription")
		return
	}
	if !allowed {
		h.sendError(client, env.RequestID, "forbidden", "not a member of conversation")
		return
	}

	count, ok := h.hub.Subscribe(client, p.ConversationID)
	if !ok {
		return
	}
	*subscribed = true

	h.sendEvent(client, "subscribed", env.RequestID, wsSubscribedPayload{
		ConversationID: p.ConversationID,
		OnlineCount:    count,
	})
	if p.ConversationID == storage.GlobalChatID {
		h.broadcastPresence(p.ConversationID, count)
	}
}

func (h *WSHandler) handleMessageSend(ctx context.Context, client *realtime.Client, env wsEnvelope, subscribed bool) {
	if !subscribed {
		h.sendError(client, env.RequestID, "invalid_payload", "must subscribe before sending messages")
		return
	}

	var p wsMessageSendPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		h.sendError(client, env.RequestID, "invalid_payload", "invalid message.send payload")
		return
	}

	res, err := h.chat.SendMessage(ctx, client.UserID, p.ConversationID, p.ClientMsgID, p.Content)
	if err != nil {
		code := "invalid_payload"
		if errors.Is(err, chat.ErrForbiddenConversation) {
			code = "forbidden"
		} else if !isChatValidationError(err) {
			h.logger.Error("ws_send_message_failed", slog.String("error", err.Error()))
			h.sendError(client, env.RequestID, "internal_error", "failed to persist message")
			return
		}
		h.sendError(client, env.RequestID, code, err.Error())
		return
	}

	h.sendEvent(client, "message.ack", env.RequestID, wsMessageAckPayload{
		ConversationID: res.Message.ConversationID,
		ClientMsgID:    res.Message.ClientMsgID,
		MessageID:      res.Message.ID,
		CreatedAt:      res.Message.CreatedAt,
	})

	if res.Created {
		h.deliverCreatedMessage(ctx, res.Message)
	}
}

func (h *WSHandler) deliverCreatedMessage(ctx context.Context, msg storage.Message) {
	payload := wsMessageCreatedPayload{
		ID:             msg.ID,
		ConversationID: msg.ConversationID,
		SenderID:       msg.SenderID,
		SenderUsername: msg.SenderUsername,
		ClientMsgID:    msg.ClientMsgID,
		Content:        msg.Content,
		CreatedAt:      msg.CreatedAt,
	}

	if msg.ConversationID == storage.GlobalChatID || h.members == nil {
		h.broadcastEvent(msg.ConversationID, "message.created", payload)
		return
	}

	frame, err := marshalEvent("message.created", "", payload)
	if err != nil {
		return
	}
	memberIDs, err := h.members.ListConversationMemberIDs(ctx, msg.ConversationID)
	if err != nil {
		h.logger.Warn("list_dm_members_failed", slog.String("error", err.Error()))
		h.hub.Broadcast(msg.ConversationID, frame)
		return
	}
	h.hub.BroadcastToRoomAndUsers(msg.ConversationID, memberIDs, frame)
}

func (h *WSHandler) isMember(ctx context.Context, conversationID, userID uuid.UUID) (bool, error) {
	if conversationID == storage.GlobalChatID {
		return true, nil
	}
	if h.members == nil {
		return false, nil
	}
	return h.members.IsConversationMember(ctx, conversationID, userID)
}

func isChatValidationError(err error) bool {
	return errors.Is(err, chat.ErrForbiddenConversation) ||
		errors.Is(err, chat.ErrInvalidClientMsgID) ||
		errors.Is(err, chat.ErrEmptyMessage) ||
		errors.Is(err, chat.ErrMessageTooLong) ||
		errors.Is(err, chat.ErrInvalidUTF8)
}

func (h *WSHandler) sendError(client *realtime.Client, requestID, code, message string) {
	h.sendEvent(client, "error", requestID, wsErrorPayload{
		Code:    code,
		Message: message,
	})
}

func (h *WSHandler) sendEvent(client *realtime.Client, eventType, requestID string, payload any) {
	frame, err := marshalEvent(eventType, requestID, payload)
	if err != nil {
		return
	}
	h.hub.Send(client, frame)
}

func (h *WSHandler) broadcastPresence(convID uuid.UUID, onlineCount int) {
	h.broadcastEvent(convID, "presence.update", wsPresenceUpdatePayload{
		ConversationID: convID,
		OnlineCount:    onlineCount,
	})
}

func (h *WSHandler) broadcastEvent(convID uuid.UUID, eventType string, payload any) {
	frame, err := marshalEvent(eventType, "", payload)
	if err != nil {
		return
	}
	h.hub.Broadcast(convID, frame)
}

func marshalEvent(eventType, requestID string, payload any) ([]byte, error) {
	return json.Marshal(wsOutboundEnvelope{
		V:         wsProtocolVersion,
		Type:      eventType,
		RequestID: requestID,
		Payload:   payload,
	})
}

func originPatternsFromURLs(rawOrigins []string) []string {
	if len(rawOrigins) == 0 {
		return nil
	}
	patterns := make([]string, 0, len(rawOrigins))
	for _, raw := range rawOrigins {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			patterns = append(patterns, u.Host)
		}
	}
	return patterns
}
