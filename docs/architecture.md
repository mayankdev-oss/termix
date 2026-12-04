# Termix v0.1.0 — Architecture & Decision Records (Minimal MVP)

## 1. System Overview

**Termix v0.1.0** is a minimal, terminal-native, real-time Global Chat built in Go:
- A single-node **modular monolith server** (`cmd/server`) backed by PostgreSQL for durable storage and an in-memory WebSocket Connection Hub for real-time fan-out.
- A **pure-Go terminal client** (`cmd/termix`) built with Bubble Tea, Lipgloss, and Bubbles, compiling cleanly with `CGO_ENABLED=0` across Linux, macOS, and Windows.

### Explicit Non-Goals (v0.1.0)
v0.1.0 omits Redis, MinIO, Kubernetes, OpenTelemetry, OAuth, per-IP rate limiting, rotating refresh tokens, multi-room/DM creation, scroll-up cursor pagination, client reconnect buffers, benchmark CLIs, and CGo dependencies.

---

## 2. Lean Modular Monolith Layout

```text
termix/
├── cmd/
│   ├── server/       # Server entrypoint, config wiring, graceful shutdown
│   └── termix/       # Pure-Go CLI & minimal Bubble Tea chat client
├── internal/
│   ├── auth/         # Argon2id password hashing & 7-day HS256 JWT tokens
│   ├── chat/         # Global Chat service, text-only & payload limits, idempotent send
│   ├── config/       # Typed env config loader with secret redaction
│   ├── realtime/     # Connection Hub, bounded send queues, single-writer WS pumps
│   ├── storage/      # pgx/v5 pool, sqlc generated code, repository layer, seeding
│   └── httpapi/      # net/http server, slog redaction middleware, Bearer auth, REST & WS
├── client/
│   ├── auth/         # 0600 local session persistence in os.UserConfigDir()/termix/
│   ├── api/          # REST client (register, login, fetch latest 50 messages)
│   ├── ws/           # WS client (Bearer header auth, backoff reconnect)
│   └── tui/          # Minimal single-screen Bubble Tea login/register + chat UI
├── migrations/       # SQL schema migrations (golang-migrate)
└── docs/             # Architecture, ADRs & wire/DB protocol specs
```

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

### 3.2 Connect & Reconnect Flow
1. Client loads JWT from `os.UserConfigDir()/termix/session.json` (or registers/logs in via REST).
2. Client fetches the latest 50 messages via `GET /v1/conversations/global/messages` and connects to `/v1/ws` with `Authorization: Bearer <token>`.
3. Client sends `subscribe` for Global Chat and streams `message.created` frames live.
4. On disconnect, client reconnects with exponential backoff and reloads the latest 50 messages.

---

## 4. Architecture Decision Records (ADRs)

### ADR-001: Single-Node Modular Monolith over Distributed Microservices
Run REST API, WebSocket Hub, and domain services in one Go binary backed by PostgreSQL; omit Redis/Kafka/Kubernetes. Keeps fan-out zero-hop and deployment trivial while preserving clean `internal/` package seams.

### ADR-002: Unified PostgreSQL Schema & Monotonic `BIGINT` Identity IDs
`messages.id` uses `BIGINT GENERATED ALWAYS AS IDENTITY` paired with `(conversation_id, id DESC)` for deterministic ordering, and `UNIQUE (conversation_id, sender_id, client_msg_id)` enforces end-to-end send idempotency at the database layer.

### ADR-003: Argon2id + 7-Day JWT Access Tokens (Minimal Auth Trade-off)
Hash passwords with Argon2id (`golang.org/x/crypto/argon2`) and issue 7-day HS256 JWTs for stateless `Authorization: Bearer` authentication on REST and WS upgrades.
- *Trade-off:* Omitting `/v1/auth/refresh` rotation and per-session revocation removes token rotation races and client retry complexity, at the cost that a valid JWT remains accepted until its 7-day expiry.

### ADR-004: Pure-Go CLI (`CGO_ENABLED=0`) with `0600` Config Storage
Persist session JSON (`token`, `username`) to `os.UserConfigDir()/termix/session.json` with `0700` directory and `0600` file permissions, avoiding CGo keyring dependencies across Linux, macOS, and Windows.

### ADR-005: `coder/websocket`, Header-Based Auth, Single-Writer Pump & Bounded Queues
Authenticate WebSocket upgrades exclusively via `Authorization: Bearer <token>` (never `?token=`), write frames from one dedicated pump goroutine per connection, and evict slow clients if their bounded outbound queue fills.

### ADR-006: Standard Library `net/http` + `log/slog` with Secret Redaction
Use `net/http.ServeMux` and `log/slog` JSON logs while redacting passwords, raw tokens, and `Authorization` headers.
