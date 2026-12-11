package realtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

type mockFrameConn struct {
	mu          sync.Mutex
	writes      [][]byte
	pings       int
	slowClosed  atomic.Bool
	writeErr    error
	pingErr     error
	writeSignal chan struct{}
}

func (m *mockFrameConn) WriteText(_ context.Context, data []byte) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	cp := append([]byte(nil), data...)
	m.mu.Lock()
	m.writes = append(m.writes, cp)
	m.mu.Unlock()
	if m.writeSignal != nil {
		select {
		case m.writeSignal <- struct{}{}:
		default:
		}
	}
	return nil
}

func (m *mockFrameConn) Ping(_ context.Context) error {
	if m.pingErr != nil {
		return m.pingErr
	}
	m.mu.Lock()
	m.pings++
	m.mu.Unlock()
	return nil
}

func (m *mockFrameConn) CloseSlow() error {
	m.slowClosed.Store(true)
	return nil
}

func TestHubSubscribeBroadcastAndSlowClientEviction(t *testing.T) {
	hub := NewHub()
	convID := uuid.New()

	fastConn := &mockFrameConn{}
	slowConn := &mockFrameConn{}

	fast := NewClient(uuid.New(), "alice", fastConn, 4)
	slow := NewClient(uuid.New(), "bob", slowConn, 1)

	hub.Register(fast)
	hub.Register(slow)

	if count, ok := hub.Subscribe(fast, convID); !ok || count != 1 {
		t.Fatalf("Subscribe fast = (%d, %v), want (1, true)", count, ok)
	}
	if count, ok := hub.Subscribe(slow, convID); !ok || count != 2 {
		t.Fatalf("Subscribe slow = (%d, %v), want (2, true)", count, ok)
	}

	// First broadcast fills slow's buffer (cap 1) and queues in fast.
	delivered, evicted := hub.Broadcast(convID, []byte(`{"id":1}`))
	if delivered != 2 || len(evicted) != 0 {
		t.Fatalf("first broadcast = (%d, %d), want (2, 0)", delivered, len(evicted))
	}

	// Second broadcast without draining slow's channel evicts slow cleanly.
	delivered, evicted = hub.Broadcast(convID, []byte(`{"id":2}`))
	if delivered != 1 || len(evicted) != 1 || evicted[0] != slow {
		t.Fatalf("second broadcast = (%d, %v), want (1, [slow])", delivered, evicted)
	}
	if !slowConn.slowClosed.Load() {
		t.Fatal("expected slow client connection to be closed on eviction")
	}
	if hub.OnlineCount(convID) != 1 {
		t.Fatalf("OnlineCount = %d, want 1 after slow client eviction", hub.OnlineCount(convID))
	}

	// Idempotent second Unregister must not panic or report drops.
	if drops := hub.Unregister(slow); len(drops) != 0 {
		t.Fatalf("expected duplicate Unregister to return nil, got %+v", drops)
	}

	// Fast client unregisters cleanly.
	drops := hub.Unregister(fast)
	if len(drops) != 1 || drops[0].ConversationID != convID || drops[0].OnlineCount != 0 {
		t.Fatalf("Unregister fast = %+v, want [{%s 0}]", drops, convID)
	}
}

func TestHubMultiRoomAndUserDeliveryDeduplication(t *testing.T) {
	hub := NewHub()
	globalID := uuid.New()
	dmID := uuid.New()

	aliceID := uuid.New()
	bobID := uuid.New()
	eveID := uuid.New()

	alice := NewClient(aliceID, "alice", &mockFrameConn{}, 4)
	bob := NewClient(bobID, "bob", &mockFrameConn{}, 4)
	eve := NewClient(eveID, "eve", &mockFrameConn{}, 4)

	hub.Register(alice)
	hub.Register(bob)
	hub.Register(eve)

	// Everyone subscribes to Global Chat; only Alice subscribes to DM so far.
	hub.Subscribe(alice, globalID)
	hub.Subscribe(bob, globalID)
	hub.Subscribe(eve, globalID)
	hub.Subscribe(alice, dmID)

	if hub.OnlineCount(globalID) != 3 || hub.OnlineCount(dmID) != 1 {
		t.Fatalf("unexpected online counts: global=%d dm=%d", hub.OnlineCount(globalID), hub.OnlineCount(dmID))
	}

	// Deliver DM frame to dmID room + {aliceID, bobID}: Alice gets 1 copy (deduped), Bob gets 1 copy, Eve gets 0.
	delivered, evicted := hub.BroadcastToRoomAndUsers(dmID, []uuid.UUID{aliceID, bobID}, []byte(`{"dm":1}`))
	if delivered != 2 || len(evicted) != 0 {
		t.Fatalf("BroadcastToRoomAndUsers = (%d, %v), want (2, [])", delivered, evicted)
	}
	if len(alice.send) != 1 || len(bob.send) != 1 || len(eve.send) != 0 {
		t.Fatalf("unexpected queue depths: alice=%d bob=%d eve=%d", len(alice.send), len(bob.send), len(eve.send))
	}
}

func TestHubConcurrencyRaceSafety(t *testing.T) {
	hub := NewHub()
	convID := uuid.New()

	const numClients = 20
	clients := make([]*Client, numClients)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var pumpWG sync.WaitGroup
	for i := range numClients {
		conn := &mockFrameConn{}
		c := NewClient(uuid.New(), "user", conn, 16)
		clients[i] = c
		hub.Register(c)
		hub.Subscribe(c, convID)

		pumpWG.Add(1)
		go func(cl *Client, fc *mockFrameConn) {
			defer pumpWG.Done()
			_ = WritePump(ctx, fc, cl, 0, time.Second)
		}(c, conn)
	}

	var sendWG sync.WaitGroup
	for range 10 {
		sendWG.Add(1)
		go func() {
			defer sendWG.Done()
			for j := range 50 {
				hub.Broadcast(convID, []byte(`{"msg":1}`))
				if j%15 == 0 {
					hub.Send(clients[j%numClients], []byte(`{"ack":1}`))
				}
			}
		}()
	}

	// Concurrently unregister half the clients while broadcasts are in flight.
	for i := range numClients / 2 {
		go hub.Unregister(clients[i])
	}

	sendWG.Wait()
	for _, c := range clients {
		hub.Unregister(c)
	}
	cancel()
	pumpWG.Wait()
}

func TestWritePumpWritesPingsAndStopsOnError(t *testing.T) {
	conn := &mockFrameConn{writeSignal: make(chan struct{}, 2)}
	client := NewClient(uuid.New(), "alice", conn, 2)
	hub := NewHub()
	hub.Register(client)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- WritePump(ctx, conn, client, 10*time.Millisecond, 100*time.Millisecond)
	}()

	hub.Send(client, []byte(`{"v":1}`))
	select {
	case <-conn.writeSignal:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for WriteText")
	}

	time.Sleep(35 * time.Millisecond)
	hub.Unregister(client)

	if err := <-errCh; err != nil {
		t.Fatalf("WritePump returned unexpected error: %v", err)
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()
	if len(conn.writes) != 1 || string(conn.writes[0]) != `{"v":1}` {
		t.Fatalf("unexpected writes: %v", conn.writes)
	}
	if conn.pings == 0 {
		t.Fatal("expected at least one keepalive ping")
	}

	// Write error terminates WritePump.
	errConn := &mockFrameConn{writeErr: errors.New("broken pipe")}
	errClient := NewClient(uuid.New(), "bob", errConn, 1)
	errClient.send <- []byte(`{"v":1}`)
	if err := WritePump(context.Background(), errConn, errClient, 0, 100*time.Millisecond); err == nil {
		t.Fatal("expected WritePump to return write error")
	}
}
