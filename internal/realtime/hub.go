package realtime

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultSendBuffer bounds outbound queued frames per connected client.
	DefaultSendBuffer = 64
	// DefaultPingInterval controls WebSocket keepalive ping cadence.
	DefaultPingInterval = 30 * time.Second
	// DefaultWriteTimeout bounds individual frame and ping writes.
	DefaultWriteTimeout = 10 * time.Second
)

// FrameConn abstracts outbound WebSocket transport operations owned by WritePump.
type FrameConn interface {
	WriteText(ctx context.Context, data []byte) error
	Ping(ctx context.Context) error
	CloseSlow() error
}

// RoomDrop describes a room subscription removed when a client disconnects.
type RoomDrop struct {
	ConversationID uuid.UUID
	OnlineCount    int
}

// Client represents a connected WebSocket subscriber in the Hub.
type Client struct {
	ID       uuid.UUID
	UserID   uuid.UUID
	Username string

	conn      FrameConn
	send      chan []byte
	rooms     map[uuid.UUID]struct{}
	closeOnce sync.Once
	evictOnce sync.Once
}

// NewClient allocates a Client with a bounded outbound channel.
func NewClient(userID uuid.UUID, username string, conn FrameConn, bufferSize int) *Client {
	if bufferSize <= 0 {
		bufferSize = DefaultSendBuffer
	}
	return &Client{
		ID:       uuid.New(),
		UserID:   userID,
		Username: username,
		conn:     conn,
		send:     make(chan []byte, bufferSize),
		rooms:    make(map[uuid.UUID]struct{}),
	}
}

func (c *Client) closeSend() {
	c.closeOnce.Do(func() {
		close(c.send)
	})
}

func (c *Client) closeSlowConn() {
	if c.conn == nil {
		return
	}
	c.evictOnce.Do(func() {
		_ = c.conn.CloseSlow()
	})
}

// Hub tracks active WebSocket clients, per-user sockets, and room subscriptions in memory.
type Hub struct {
	mu          sync.RWMutex
	clients     map[*Client]struct{}
	userClients map[uuid.UUID]map[*Client]struct{}
	rooms       map[uuid.UUID]map[*Client]struct{}
}

// NewHub constructs an empty Connection Hub.
func NewHub() *Hub {
	return &Hub{
		clients:     make(map[*Client]struct{}),
		userClients: make(map[uuid.UUID]map[*Client]struct{}),
		rooms:       make(map[uuid.UUID]map[*Client]struct{}),
	}
}

// Register adds a newly upgraded client to the Hub.
func (h *Hub) Register(c *Client) {
	if c == nil {
		return
	}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	if c.UserID != uuid.Nil {
		uc := h.userClients[c.UserID]
		if uc == nil {
			uc = make(map[*Client]struct{})
			h.userClients[c.UserID] = uc
		}
		uc[c] = struct{}{}
	}
	h.mu.Unlock()
}

// Subscribe attaches a registered client to convID without dropping existing subscriptions.
func (h *Hub) Subscribe(c *Client, convID uuid.UUID) (int, bool) {
	if c == nil || convID == uuid.Nil {
		return 0, false
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if _, ok := h.clients[c]; !ok {
		return 0, false
	}

	room := h.rooms[convID]
	if room == nil {
		room = make(map[*Client]struct{})
		h.rooms[convID] = room
	}
	room[c] = struct{}{}
	c.rooms[convID] = struct{}{}
	return len(room), true
}

// Unregister removes c from the Hub, clears all room subscriptions, and closes its send channel once.
func (h *Hub) Unregister(c *Client) []RoomDrop {
	if c == nil {
		return nil
	}

	h.mu.Lock()
	if _, ok := h.clients[c]; !ok {
		h.mu.Unlock()
		return nil
	}
	delete(h.clients, c)

	if c.UserID != uuid.Nil {
		if uc := h.userClients[c.UserID]; uc != nil {
			delete(uc, c)
			if len(uc) == 0 {
				delete(h.userClients, c.UserID)
			}
		}
	}

	var drops []RoomDrop
	for convID := range c.rooms {
		remaining := h.removeFromRoomLocked(c, convID)
		drops = append(drops, RoomDrop{
			ConversationID: convID,
			OnlineCount:    remaining,
		})
	}
	clear(c.rooms)
	c.closeSend()
	h.mu.Unlock()
	return drops
}

func (h *Hub) removeFromRoomLocked(c *Client, convID uuid.UUID) int {
	room := h.rooms[convID]
	if room == nil {
		return 0
	}
	delete(room, c)
	if len(room) == 0 {
		delete(h.rooms, convID)
		return 0
	}
	return len(room)
}

// OnlineCount returns the number of active clients currently subscribed to convID.
func (h *Hub) OnlineCount(convID uuid.UUID) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms[convID])
}

// Send enqueues frame for a single registered client without blocking, evicting if its buffer is full.
func (h *Hub) Send(c *Client, frame []byte) bool {
	if c == nil {
		return false
	}

	h.mu.RLock()
	if _, ok := h.clients[c]; !ok {
		h.mu.RUnlock()
		return false
	}
	select {
	case c.send <- frame:
		h.mu.RUnlock()
		return true
	default:
		h.mu.RUnlock()
		h.evict(c)
		return false
	}
}

// Broadcast delivers frame to every subscriber of convID and evicts any slow clients whose send queue is full.
func (h *Hub) Broadcast(convID uuid.UUID, frame []byte) (delivered int, evicted []*Client) {
	h.mu.RLock()
	room := h.rooms[convID]
	for c := range room {
		select {
		case c.send <- frame:
			delivered++
		default:
			evicted = append(evicted, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range evicted {
		h.evict(c)
	}
	return delivered, evicted
}

// BroadcastToRoomAndUsers delivers frame once per unique active socket subscribed to convID or belonging to any user in userIDs.
func (h *Hub) BroadcastToRoomAndUsers(convID uuid.UUID, userIDs []uuid.UUID, frame []byte) (delivered int, evicted []*Client) {
	h.mu.RLock()
	targets := make(map[*Client]struct{})
	for c := range h.rooms[convID] {
		targets[c] = struct{}{}
	}
	for _, uid := range userIDs {
		for c := range h.userClients[uid] {
			targets[c] = struct{}{}
		}
	}

	for c := range targets {
		select {
		case c.send <- frame:
			delivered++
		default:
			evicted = append(evicted, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range evicted {
		h.evict(c)
	}
	return delivered, evicted
}

func (h *Hub) evict(c *Client) {
	h.Unregister(c)
	c.closeSlowConn()
}

// CloseAll unregisters and disconnects every active client (e.g. during server shutdown).
func (h *Hub) CloseAll() {
	h.mu.Lock()
	all := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		all = append(all, c)
	}
	h.mu.Unlock()

	for _, c := range all {
		h.evict(c)
	}
}

// WritePump drains client.send on a single goroutine and emits periodic keepalive pings.
func WritePump(ctx context.Context, conn FrameConn, client *Client, pingInterval, writeTimeout time.Duration) error {
	if writeTimeout <= 0 {
		writeTimeout = DefaultWriteTimeout
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if pingInterval > 0 {
		ticker = time.NewTicker(pingInterval)
		tickCh = ticker.C
		defer ticker.Stop()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case frame, ok := <-client.send:
			if !ok {
				return nil
			}
			writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.WriteText(writeCtx, frame)
			cancel()
			if err != nil {
				return err
			}
		case <-tickCh:
			pingCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return err
			}
		}
	}
}
