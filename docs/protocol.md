# Termix v0.1.0 — Unified DB Schema, REST API & WebSocket v1 Protocol

## 1. Unified PostgreSQL Schema

All timestamps use `TIMESTAMPTZ` in UTC. UUIDs use `UUID`.

### 1.1 `users`
Stores user identity and Argon2id password hash directly (no separate `credentials` table).

```sql
CREATE TABLE users (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_users_username_len CHECK (char_length(username) BETWEEN 3 AND 32),
    CONSTRAINT chk_users_username_fmt CHECK (username ~ '^[a-zA-Z0-9_-]+$')
);
```

### 1.2 `sessions`
Tracks rotating opaque refresh tokens. Raw refresh tokens are never stored; only their cryptographic hash (`refresh_token_hash`, e.g., SHA-256 hex) is persisted.

```sql
CREATE TABLE sessions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    refresh_token_hash TEXT NOT NULL UNIQUE,
    expires_at         TIMESTAMPTZ NOT NULL,
    revoked_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_sessions_user_id ON sessions (user_id);
CREATE INDEX idx_sessions_expires_at ON sessions (expires_at);
```

### 1.3 `conversations`
Global Chat is seeded during migrations/startup with a deterministic UUID (`00000000-0000-0000-0000-000000000001`), `type = 'global'`, and `name = 'Global Chat'`.

```sql
CREATE TABLE conversations (
    id         UUID PRIMARY KEY,
    type       TEXT NOT NULL CHECK (type IN ('global')),
    name       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

### 1.4 `messages`
Uses `BIGINT GENERATED ALWAYS AS IDENTITY` for monotonic keyset cursor pagination and a composite unique constraint for end-to-end send idempotency.

```sql
CREATE TABLE messages (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    sender_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_msg_id   UUID NOT NULL,
    content         TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_messages_content_len CHECK (char_length(content) BETWEEN 1 AND 2000),
    CONSTRAINT uq_messages_idempotency UNIQUE (conversation_id, sender_id, client_msg_id)
);

CREATE INDEX idx_messages_conv_id_desc ON messages (conversation_id, id DESC);
```

---

## 2. REST API v1 Specification

### 2.1 Conventions & Error Envelope
- **Base path:** `/v1` (except `/healthz`)
- **Content-Type:** `application/json; charset=utf-8`
- **Authentication:** `Authorization: Bearer <access_token>` header on all protected endpoints.
- **Rate Limiting:** Per-IP token-bucket limiter; exceeded limits return `429 Too Many Requests`.
- **Logging Policy:** Never log passwords, raw refresh/access tokens, or `Authorization` headers.
- **Standard Error Response:**

```json
{
  "error": {
    "code": "invalid_credentials",
    "message": "invalid username or password"
  }
}
```

### 2.2 Health Check
- **`GET /healthz`**
  - `200 OK`: `{"status":"ok"}`

### 2.3 Auth Endpoints

#### `POST /v1/auth/register`
Creates a user account and initial rotating session.
- **Request:**
  ```json
  {
    "username": "alice",
    "password": "correct-horse-battery-staple"
  }
  ```
- **Responses:**
  - `201 Created`:
    ```json
    {
      "user": {
        "id": "550e8400-e29b-41d4-a716-446655440000",
        "username": "alice",
        "created_at": "2026-11-26T16:30:00Z"
      },
      "tokens": {
        "access_token": "<jwt>",
        "refresh_token": "<opaque-token>",
        "expires_in": 900
      }
    }
    ```
  - `400 Bad Request` (`invalid_input`) — invalid username format or password policy failure (e.g. `< 8` or `> 128` bytes).
  - `409 Conflict` (`username_taken`) — username already exists.

#### `POST /v1/auth/login`
Verifies Argon2id hash and creates a new session.
- **Request:** `{"username": "alice", "password": "..."}`
- **Responses:**
  - `200 OK`: Same shape as `/v1/auth/register`.
  - `401 Unauthorized` (`invalid_credentials`).

#### `POST /v1/auth/refresh`
Rotates an opaque refresh token (single-use).
- **Request:**
  ```json
  {
    "refresh_token": "<opaque-token>"
  }
  ```
- **Behavior:**
  - Looks up `sessions` by `SHA-256(refresh_token)`.
  - If the session is valid (`revoked_at IS NULL` and `expires_at > now()`), revokes the old session and inserts a new session row atomically, returning a fresh access + refresh token pair.
  - **Reuse Detection:** If `revoked_at IS NOT NULL`, a rotated token was replayed; all active sessions for that `user_id` are revoked immediately and `401 Unauthorized` is returned.
- **Responses:**
  - `200 OK`: `{"tokens": {"access_token": "<jwt>", "refresh_token": "<new-opaque-token>", "expires_in": 900}}`
  - `401 Unauthorized` (`invalid_refresh_token`).

#### `POST /v1/auth/logout`
Requires `Authorization: Bearer <access_token>`.
- **Request:** `{"refresh_token": "<opaque-token>"}`
- **Responses:**
  - `204 No Content` — revokes the matching session belonging to the authenticated user.
  - `401 Unauthorized` (`unauthorized`).

### 2.4 Conversation & Message History Endpoints (Bearer Auth Required)

#### `GET /v1/conversations/global`
Returns metadata for the seeded Global Chat conversation.
- **Response (`200 OK`):**
  ```json
  {
    "conversation": {
      "id": "00000000-0000-0000-0000-000000000001",
      "type": "global",
      "name": "Global Chat",
      "created_at": "2026-11-26T00:00:00Z"
    }
  }
  ```

#### `GET /v1/conversations/{id}/messages`
Cursor-based pagination over `messages` using the `(conversation_id, id DESC)` index.
- **Query Parameters:**
  - `limit`: optional integer (`1..100`, default `50`).
  - `before_id`: optional `int64` (`id < before_id`) for upward scroll pagination.
  - `after_id`: optional `int64` (`id > after_id`) for reconnect missed-message sync.
  - `before_id` and `after_id` are **mutually exclusive** (providing both returns `400 Bad Request`).
  - If neither is provided, returns the most recent `limit` messages.
- **Ordering:** Messages in the response array are always ordered ascending by `id` (`id ASC`) so clients can prepend (`before_id`) or append (`after_id`) consistently.
- **Response (`200 OK`):**
  ```json
  {
    "messages": [
      {
        "id": 101,
        "conversation_id": "00000000-0000-0000-0000-000000000001",
        "sender_id": "550e8400-e29b-41d4-a716-446655440000",
        "sender_username": "alice",
        "client_msg_id": "a9b1c2d3-e4f5-4678-9012-3456789abcdef0",
        "content": "hello termix",
        "created_at": "2026-11-26T16:31:00Z"
      }
    ],
    "has_more": false
  }
  ```

---

## 3. WebSocket v1 Protocol (`/v1/ws`)

### 3.1 Upgrade & Security Rules
- **Endpoint:** `GET /v1/ws`
- **Authentication:** `Authorization: Bearer <access_token>` HTTP header during upgrade. Query parameter auth (`?token=...`) is explicitly disallowed.
- **Origin Check:** Configured allowed origins are enforced when an `Origin` header is present (native CLI requests without an `Origin` header are permitted when authenticated).
- **Frame Type & Size Limits:**
  - Text JSON frames only; binary frames are rejected.
  - Maximum inbound frame size: **4,096 bytes** (`SetReadLimit`).
  - Text content must be UTF-8, trimmed non-empty, and `1..2000` characters.
- **Liveness & Backpressure:**
  - Single writer goroutine per connection.
  - Server-driven WebSocket `Ping` interval (`30s`) and read deadline (`60s`) refreshed on `Pong` / inbound frames.
  - Bounded per-client outbound channel (e.g., `64` messages); if full, the client is evicted cleanly.

### 3.2 Versioned JSON Envelope
All client and server frames use:

```json
{
  "v": 1,
  "type": "<event_type>",
  "request_id": "<optional-uuid>",
  "payload": {}
}
```

Any frame with `v != 1`, unknown `type`, or malformed `payload` yields an `error` event (or connection close on protocol violation).

### 3.3 Client -> Server Events

1. **`subscribe`** — Subscribe the connection to Global Chat updates.
   ```json
   {
     "v": 1,
     "type": "subscribe",
     "request_id": "req-1",
     "payload": {
       "conversation_id": "00000000-0000-0000-0000-000000000001"
     }
   }
   ```
   *v0.1.0 constraint:* Only the seeded Global Chat `conversation_id` is accepted.

2. **`message.send`** — Send a text message idempotently.
   ```json
   {
     "v": 1,
     "type": "message.send",
     "request_id": "req-2",
     "payload": {
       "conversation_id": "00000000-0000-0000-0000-000000000001",
       "client_msg_id": "a9b1c2d3-e4f5-4678-9012-3456789abcdef0",
       "content": "hello world"
     }
   }
   ```
   - `client_msg_id` must be a valid non-nil UUID.
   - If `(conversation_id, sender_id, client_msg_id)` already exists in `messages`, the server returns `message.ack` with the existing `message_id` and `created_at` without broadcasting a duplicate `message.created`.

### 3.4 Server -> Client Events

1. **`subscribed`** — Sent in response to `subscribe`.
   ```json
   {
     "v": 1,
     "type": "subscribed",
     "request_id": "req-1",
     "payload": {
       "conversation_id": "00000000-0000-0000-0000-000000000001",
       "online_count": 12
     }
   }
   ```

2. **`presence.update`** — Broadcast when subscribed connection count changes.
   ```json
   {
     "v": 1,
     "type": "presence.update",
     "payload": {
       "conversation_id": "00000000-0000-0000-0000-000000000001",
       "online_count": 13
     }
   }
   ```

3. **`message.ack`** — Sent only to the sender confirming persistence.
   ```json
   {
     "v": 1,
     "type": "message.ack",
     "request_id": "req-2",
     "payload": {
       "conversation_id": "00000000-0000-0000-0000-000000000001",
       "client_msg_id": "a9b1c2d3-e4f5-4678-9012-3456789abcdef0",
       "message_id": 101,
       "created_at": "2026-11-26T16:31:00Z"
     }
   }
   ```

4. **`message.created`** — Broadcast to all subscribers of `conversation_id`.
   ```json
   {
     "v": 1,
     "type": "message.created",
     "payload": {
       "id": 101,
       "conversation_id": "00000000-0000-0000-0000-000000000001",
       "sender_id": "550e8400-e29b-41d4-a716-446655440000",
       "sender_username": "alice",
       "client_msg_id": "a9b1c2d3-e4f5-4678-9012-3456789abcdef0",
       "content": "hello world",
       "created_at": "2026-11-26T16:31:00Z"
     }
   }
   ```

5. **`error`** — Non-fatal event validation or authorization error.
   ```json
   {
     "v": 1,
     "type": "error",
     "request_id": "req-2",
     "payload": {
       "code": "invalid_payload",
       "message": "content must be between 1 and 2000 characters"
     }
   }
   ```
