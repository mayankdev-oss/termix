# Termix v0.1.0 — Architecture & Decision Records

## 1. System Overview

**Termix v0.1.0** is a minimal, terminal-native, real-time Global Chat built in Go. It consists of:
- A single-node **modular monolith server** (`cmd/server`) backed by PostgreSQL for durable state and an in-memory WebSocket Connection Hub for low-latency message fan-out.
- A **pure-Go terminal client** (`cmd/termix`) built with Bubble Tea, Lipgloss, and Bubbles, compiling cleanly with `CGO_ENABLED=0` across Linux, macOS, and Windows.
- A **load benchmark tool** (`cmd/benchmark`) to validate single-node performance at 1,000+ concurrent WebSocket connections.

### Explicit Non-Goals (v0.1.0)
To avoid premature operational complexity, v0.1.0 explicitly excludes Redis, MinIO/object storage, Kubernetes manifests, OpenTelemetry, OAuth providers, multi-room/DM creation, binary attachments, and CGo dependencies.

---

## 2. Lean Modular Monolith Layout

```text
termix/
├── cmd/
│   ├── server/       # Server entrypoint, config wiring, graceful shutdown
│   ├── termix/       # Pure-Go CLI & Bubble Tea TUI entrypoint
│   └── benchmark/    # Load-testing CLI (1,000 concurrent WS connections)
├── internal/
│   ├── auth/         # Argon2id hashing, JWT access tokens, refresh token rotation
│   ├── chat/         # Global Chat service, text-only & payload limits, idempotent send
│   ├── realtime/     # Connection Hub, bounded send queues, single-writer WS pumps
│   ├── storage/      # pgx/v5 pool, sqlc generated code, repository layer, seeding
│   └── httpapi/      # net/http server, slog middleware, Bearer auth, rate limiter, handlers
├── client/
│   ├── auth/         # 0600 local session persistence in os.UserConfigDir()/termix/
│   ├── api/          # REST client with transparent access-token refresh
│   ├── ws/           # WS client with exponential backoff & subscribe-before-sync
│   └── tui/          # Bubble Tea models, viewport, composer & Lipgloss theme
├── migrations/       # SQL schema migrations (golang-migrate)
├── docs/             # Architecture, ADRs & wire/DB protocol specs
└── benchmarks/       # Recorded single-node benchmark reports
```

### Dependency Direction
- `httpapi` -> `auth`, `chat`, `realtime`
- `chat` -> `storage`
- `auth` -> `storage`
- `realtime` has no dependency on `httpapi` or `storage`; it owns active client registrations, subscriptions, and bounded outbound frame dispatch.
- `client/*` shares no runtime state with `internal/*` (only documented HTTP/WS contracts).

---

## 3. Core Flows

### 3.1 Message Send & Fan-Out Path

```text
Client                    httpapi / WS Reader          chat / storage            realtime.Hub             WS Writer Pump
  |                              |                           |                         |                         |
  |-- message.send (client_msg_id)->                         |                         |                         |
  |                              |-- validate text & size -->|                         |                         |
  |                              |                           |-- INSERT ... ON CONFLICT|                         |
  |                              |                           |   DO NOTHING / SELECT   |                         |
  |                              |<-- persisted Message -----|                         |                         |
  |<-- message.ack --------------|                                                     |                         |
  |                              |-- Broadcast(conversation_id, message.created) ----->|                         |
  |                              |                                                     |-- non-blocking enqueue->|
  |                              |                                                     |   (evict if queue full) |--> WS Write
```

### 3.2 Reconnect: Subscribe-Before-Sync

To guarantee zero missed messages and zero duplicates across transient disconnects:
1. Client reconnects WebSocket using `Authorization: Bearer <access_token>` (refreshing via REST first if expired).
2. Client sends `subscribe` for Global Chat and enters **buffering mode**: incoming `message.created` events are pushed into an in-memory buffer rather than rendered immediately.
3. Client calls `GET /v1/conversations/{id}/messages?after_id=<last_seen_id>` over REST.
4. Client merges REST results with the buffered WS frames, **deduplicating by server-assigned `id`** and sorting ascending by `id`.
5. Client flushes the merged slice into the UI state, updates `last_seen_id`, and switches to live streaming.

---

## 4. Architecture Decision Records (ADRs)

### ADR-001: Single-Node Modular Monolith over Distributed Microservices
- **Context:** v0.1.0 targets up to ~1,000 concurrent WebSocket connections on a single node.
- **Decision:** Run REST API, WebSocket Hub, and domain services in one Go binary backed by PostgreSQL; omit Redis/Kafka/Kubernetes.
- **Consequences:**
  - *Pros:* Zero network hops for fan-out, atomic SQL transactions, trivial local debugging (`go test -race`), single binary deployment.
  - *Cons:* Horizontal scaling across multiple server instances is deferred to v0.2+ (when an external pub/sub adapter can be plugged behind `realtime`).

### ADR-002: Unified PostgreSQL Schema & Monotonic `BIGINT` Identity IDs
- **Context:** Chat pagination and reconnect sync require a deterministic total ordering of messages per conversation.
- **Decision:**
  - Store `password_hash` directly on `users` (no separate `credentials` table).
  - Use `id BIGINT GENERATED ALWAYS AS IDENTITY` as the primary key on `messages`, paired with composite index `(conversation_id, id DESC)`.
  - Enforce idempotency at the database layer via `UNIQUE (conversation_id, sender_id, client_msg_id)`.
- **Consequences:**
  - *Pros:* Cursor pagination (`id < before_id`, `id > after_id`) is fast, gap-tolerant, and immune to clock skew or identical `created_at` timestamps; retries with the same `client_msg_id` cannot create duplicate rows.
  - *Cons:* Sequential `BIGINT` IDs reveal message volume; acceptable for Global Chat v0.1.0.

### ADR-003: Argon2id + Short-Lived JWTs + Rotating Opaque Refresh Tokens
- **Context:** Terminal clients persist sessions across restarts and reconnect frequently without re-entering passwords.
- **Decision:**
  - Hash passwords with Argon2id (`golang.org/x/crypto/argon2`) using per-user cryptographic salts and constant-time comparison.
  - Issue short-lived JWT access tokens for stateless `Authorization: Bearer` validation on REST and WS upgrades.
  - Issue high-entropy opaque refresh tokens stored only as hashes (`refresh_token_hash`) in `sessions`, rotated on every `/refresh` call with reuse detection.
- **Consequences:**
  - *Pros:* Fast stateless request auth; stolen refresh tokens are detectable on reuse and revocable server-side without waiting for JWT expiry.
  - *Cons:* A compromised access token remains valid until its short TTL expires.

### ADR-004: Pure-Go CLI (`CGO_ENABLED=0`) with `0600` Config Storage
- **Context:** Users run `termix` across Linux, macOS, Windows, and headless SSH sessions.
- **Decision:** Avoid CGo and OS keyring libraries; persist session JSON to `os.UserConfigDir()/termix/session.json` with `0700` directory and `0600` file permissions.
- **Consequences:**
  - *Pros:* Zero-dependency cross-compilation (`CGO_ENABLED=0`) and deterministic behavior in headless terminals.
  - *Cons:* Tokens rely on OS user-level filesystem permissions rather than hardware/OS keychains.

### ADR-005: `coder/websocket`, Header-Based Auth, Single-Writer Pump & Bounded Queues
- **Context:** Concurrent writes to a WebSocket connection corrupt frames or panic; slow consumers can exhaust server memory if outbound buffers grow unbounded.
- **Decision:**
  - Authenticate WebSocket upgrades exclusively via the `Authorization: Bearer <token>` HTTP header (never `?token=` query parameters).
  - Enforce one dedicated writer goroutine (pump) per connection draining a bounded outbound channel.
  - If a client's outbound channel is full when broadcasting, drop/evict the slow client cleanly and close its connection.
- **Consequences:**
  - *Pros:* Credentials never appear in URLs, reverse-proxy logs, or shell histories; memory per connection stays strictly bounded under fan-out spikes; `-race` stays clean.
  - *Cons:* Slow/stalled clients are disconnected and must recover via subscribe-before-sync.

### ADR-006: Standard Library `net/http` + `log/slog` with Secret Redaction
- **Context:** Go 1.22+ `net/http.ServeMux` supports method and path-parameter routing natively.
- **Decision:** Use `net/http` directly with `log/slog` JSON structured logging, explicitly redacting passwords, raw tokens, and `Authorization` headers.
- **Consequences:**
  - *Pros:* Minimal dependency footprint, standard middleware signatures, zero risk of credential leaks in logs.
