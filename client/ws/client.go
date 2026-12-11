package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/mayankdev-oss/termix/client/api"
)

const (
	wsProtocolVersion     = 1
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 15 * time.Second
	defaultDialTimeout    = 10 * time.Second
	defaultWriteTimeout   = 5 * time.Second
	defaultEventBuf       = 64
	defaultOutboundBuf    = 32
)

// GlobalChatID is the deterministic UUID for Global Chat.
var GlobalChatID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

var (
	// ErrNotConnected indicates SendText was called while the WebSocket is disconnected.
	ErrNotConnected = errors.New("websocket not connected")
	// ErrClientClosed indicates the WebSocket client has been closed.
	ErrClientClosed = errors.New("websocket client closed")
	// ErrEmptyMessage indicates empty or whitespace-only text.
	ErrEmptyMessage = errors.New("message cannot be empty")
)

// EventKind identifies asynchronous events delivered to callers via Events().
type EventKind int

const (
	EventConnected EventKind = iota + 1
	EventDisconnected
	EventMessageCreated
	EventMessageAck
	EventPresence
	EventError
)

// MessageAck confirms server persistence of a client_msg_id.
type MessageAck struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	ClientMsgID    uuid.UUID `json:"client_msg_id"`
	MessageID      int64     `json:"message_id"`
	CreatedAt      time.Time `json:"created_at"`
}

// Event represents a WebSocket lifecycle event or server push frame.
type Event struct {
	Kind        EventKind
	OnlineCount int
	History     []api.Message
	Message     *api.Message
	Ack         *MessageAck
	Code        string
	Detail      string
	Err         error
}

// HistoryFetcher loads the latest Global Chat messages on connect/reconnect.
type HistoryFetcher func(ctx context.Context) ([]api.Message, error)

// Config configures the Termix WebSocket client.
type Config struct {
	BaseURL        string
	AccessToken    string
	ConversationID uuid.UUID
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	DialTimeout    time.Duration
	WriteTimeout   time.Duration
	FetchHistory   HistoryFetcher
}

type outboundReq struct {
	payload []byte
	errCh   chan error
}

type activeSession struct {
	sendCh chan outboundReq
	done   chan struct{}
}

type envelope struct {
	V         int             `json:"v"`
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

type outboundEnvelope struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	RequestID string `json:"request_id,omitempty"`
	Payload   any    `json:"payload"`
}

// Client manages an auto-reconnecting authenticated WebSocket connection for Global Chat.
type Client struct {
	cfg    Config
	wsURL  string
	events chan Event

	ctx    context.Context
	cancel context.CancelFunc

	startOnce sync.Once
	closeOnce sync.Once
	loopDone  chan struct{}

	mu     sync.RWMutex
	active *activeSession
	closed bool
}

// NewClient validates cfg and creates a Client (call Start to begin connecting).
func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.AccessToken) == "" {
		return nil, errors.New("access token is required")
	}
	wsURL, err := WSURLFromBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	if cfg.ConversationID == uuid.Nil {
		cfg.ConversationID = GlobalChatID
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		cfg:      cfg,
		wsURL:    wsURL,
		events:   make(chan Event, defaultEventBuf),
		ctx:      ctx,
		cancel:   cancel,
		loopDone: make(chan struct{}),
	}, nil
}

// Start launches the background connection and reconnect loop (idempotent).
func (c *Client) Start() {
	c.startOnce.Do(func() {
		go c.runLoop()
	})
}

// Events returns the channel receiving lifecycle and server push events.
func (c *Client) Events() <-chan Event {
	return c.events
}

// SendText sends a text message to the default configured conversation and returns its client_msg_id.
func (c *Client) SendText(ctx context.Context, content string) (uuid.UUID, error) {
	return c.SendTextTo(ctx, c.cfg.ConversationID, content)
}

// SendTextTo sends a text message to conversationID on the active WebSocket and returns its client_msg_id.
func (c *Client) SendTextTo(ctx context.Context, conversationID uuid.UUID, content string) (uuid.UUID, error) {
	if conversationID == uuid.Nil {
		conversationID = c.cfg.ConversationID
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return uuid.Nil, ErrEmptyMessage
	}

	clientMsgID := uuid.New()
	raw, err := json.Marshal(outboundEnvelope{
		V:         wsProtocolVersion,
		Type:      "message.send",
		RequestID: clientMsgID.String(),
		Payload: map[string]any{
			"conversation_id": conversationID,
			"client_msg_id":   clientMsgID,
			"content":         trimmed,
		},
	})
	if err != nil {
		return uuid.Nil, err
	}

	if err := c.sendFrame(ctx, raw); err != nil {
		return uuid.Nil, err
	}
	return clientMsgID, nil
}

// Subscribe sends a subscribe frame for an additional conversation (such as a DM) on the active socket.
func (c *Client) Subscribe(ctx context.Context, conversationID uuid.UUID) error {
	if conversationID == uuid.Nil {
		return errors.New("conversation_id is required")
	}
	raw, err := json.Marshal(outboundEnvelope{
		V:         wsProtocolVersion,
		Type:      "subscribe",
		RequestID: uuid.NewString(),
		Payload: map[string]any{
			"conversation_id": conversationID,
		},
	})
	if err != nil {
		return err
	}
	return c.sendFrame(ctx, raw)
}

func (c *Client) sendFrame(ctx context.Context, raw []byte) error {
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return ErrClientClosed
	}
	sess := c.active
	c.mu.RUnlock()

	if sess == nil {
		return ErrNotConnected
	}

	req := outboundReq{
		payload: raw,
		errCh:   make(chan error, 1),
	}

	select {
	case sess.sendCh <- req:
	case <-sess.done:
		return ErrNotConnected
	case <-c.ctx.Done():
		return ErrClientClosed
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case writeErr := <-req.errCh:
		return writeErr
	case <-sess.done:
		return ErrNotConnected
	case <-c.ctx.Done():
		return ErrClientClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close shuts down the WebSocket client and waits for background goroutines to exit.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.active = nil
		c.mu.Unlock()

		c.cancel()
		// If Start was never called, close loopDone immediately so Close doesn't block.
		c.startOnce.Do(func() {
			close(c.loopDone)
			close(c.events)
		})
	})
	<-c.loopDone
	return nil
}

func (c *Client) runLoop() {
	defer close(c.loopDone)
	defer close(c.events)

	attempt := 0
	for {
		if c.ctx.Err() != nil {
			return
		}

		subscribedOK, err := c.runOnce()
		if c.ctx.Err() != nil {
			return
		}
		if subscribedOK {
			attempt = 0
		}

		c.emit(Event{
			Kind: EventDisconnected,
			Err:  err,
		})

		delay := BackoffDelay(attempt, c.cfg.InitialBackoff, c.cfg.MaxBackoff)
		attempt++

		timer := time.NewTimer(delay)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Client) runOnce() (bool, error) {
	dialCtx, dialCancel := context.WithTimeout(c.ctx, c.cfg.DialTimeout)
	defer dialCancel()

	headers := http.Header{
		"Authorization": []string{"Bearer " + c.cfg.AccessToken},
	}
	conn, _, err := websocket.Dial(dialCtx, c.wsURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		return false, err
	}

	connCtx, connCancel := context.WithCancel(c.ctx)
	defer func() {
		connCancel()
		_ = conn.CloseNow()
	}()

	onlineCount, err := c.subscribe(connCtx, conn)
	if err != nil {
		return false, err
	}

	var history []api.Message
	if c.cfg.FetchHistory != nil {
		histCtx, histCancel := context.WithTimeout(connCtx, c.cfg.DialTimeout)
		msgs, histErr := c.cfg.FetchHistory(histCtx)
		histCancel()
		if histErr != nil {
			c.emit(Event{
				Kind:   EventError,
				Code:   "history_sync_failed",
				Detail: histErr.Error(),
				Err:    histErr,
			})
		} else {
			history = msgs
		}
	}

	sess := &activeSession{
		sendCh: make(chan outboundReq, defaultOutboundBuf),
		done:   make(chan struct{}),
	}
	c.setActive(sess)

	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		c.writePump(connCtx, conn, sess, connCancel)
	}()
	defer func() {
		connCancel()
		c.clearActive(sess)
		close(sess.done)
		writerWG.Wait()
	}()

	c.emit(Event{
		Kind:        EventConnected,
		OnlineCount: onlineCount,
		History:     history,
	})

	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil {
			return true, err
		}
		if msgType != websocket.MessageText {
			continue
		}
		c.handleServerFrame(data)
	}
}

func (c *Client) subscribe(ctx context.Context, conn *websocket.Conn) (int, error) {
	reqID := uuid.NewString()
	subFrame, err := json.Marshal(outboundEnvelope{
		V:         wsProtocolVersion,
		Type:      "subscribe",
		RequestID: reqID,
		Payload: map[string]any{
			"conversation_id": c.cfg.ConversationID,
		},
	})
	if err != nil {
		return 0, err
	}

	writeCtx, writeCancel := context.WithTimeout(ctx, c.cfg.WriteTimeout)
	err = conn.Write(writeCtx, websocket.MessageText, subFrame)
	writeCancel()
	if err != nil {
		return 0, fmt.Errorf("send subscribe: %w", err)
	}

	readCtx, readCancel := context.WithTimeout(ctx, c.cfg.DialTimeout)
	defer readCancel()

	for {
		msgType, data, err := conn.Read(readCtx)
		if err != nil {
			return 0, fmt.Errorf("await subscribed: %w", err)
		}
		if msgType != websocket.MessageText {
			continue
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		switch env.Type {
		case "subscribed":
			var p struct {
				OnlineCount int `json:"online_count"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			return p.OnlineCount, nil
		case "error":
			var p struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			return 0, fmt.Errorf("subscribe rejected (%s): %s", p.Code, p.Message)
		}
	}
}

func (c *Client) writePump(ctx context.Context, conn *websocket.Conn, sess *activeSession, connCancel context.CancelFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.done:
			return
		case req := <-sess.sendCh:
			writeCtx, cancel := context.WithTimeout(ctx, c.cfg.WriteTimeout)
			err := conn.Write(writeCtx, websocket.MessageText, req.payload)
			cancel()
			req.errCh <- err
			if err != nil {
				connCancel()
				return
			}
		}
	}
}

func (c *Client) handleServerFrame(data []byte) {
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil || env.V != wsProtocolVersion {
		return
	}

	switch env.Type {
	case "message.created":
		var msg api.Message
		if err := json.Unmarshal(env.Payload, &msg); err == nil {
			c.emit(Event{Kind: EventMessageCreated, Message: &msg})
		}
	case "message.ack":
		var ack MessageAck
		if err := json.Unmarshal(env.Payload, &ack); err == nil {
			c.emit(Event{Kind: EventMessageAck, Ack: &ack})
		}
	case "presence.update":
		var p struct {
			OnlineCount int `json:"online_count"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil {
			c.emit(Event{Kind: EventPresence, OnlineCount: p.OnlineCount})
		}
	case "error":
		var p struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil {
			c.emit(Event{Kind: EventError, Code: p.Code, Detail: p.Message})
		}
	}
}

func (c *Client) setActive(sess *activeSession) {
	c.mu.Lock()
	if !c.closed {
		c.active = sess
	}
	c.mu.Unlock()
}

func (c *Client) clearActive(sess *activeSession) {
	c.mu.Lock()
	if c.active == sess {
		c.active = nil
	}
	c.mu.Unlock()
}

func (c *Client) emit(ev Event) {
	select {
	case c.events <- ev:
	case <-c.ctx.Done():
	}
}

// WSURLFromBase converts an http(s):// or ws(s):// server base URL to its /v1/ws WebSocket endpoint.
func WSURLFromBase(baseURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", baseURL)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/ws"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// BackoffDelay computes bounded exponential backoff delay for retry attempt >= 0.
func BackoffDelay(attempt int, initial, maxDelay time.Duration) time.Duration {
	if initial <= 0 {
		initial = defaultInitialBackoff
	}
	if maxDelay < initial {
		maxDelay = initial
	}
	if attempt <= 0 {
		return initial
	}
	delay := initial
	for range attempt {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}
