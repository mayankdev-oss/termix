# Termix v0.1.0 — Unified DB Schema, REST API & WebSocket v1 Protocol (Minimal MVP)

## 1. Unified PostgreSQL Schema

All timestamps use `TIMESTAMPTZ` in UTC. UUIDs use `UUID`.

### 1.1 `users`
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
Retained in schema (`migrations/000001_init_schema.up.sql`) and repository layer for future refresh-token support; unused by the minimal v0.1.0 7-day JWT auth flow.

### 1.3 `conversations`, `conversation_members`, and `dm_pairs`
- Global Chat is seeded with UUID `00000000-0000-0000-0000-000000000001`, `type = 'global'`, and `name = 'Global Chat'`.
- `conversations.type` supports `'global'` and `'dm'` (`migrations/000002_add_dms.up.sql`).
- `conversation_members (conversation_id, user_id)` authorizes DM reads and writes.
- `dm_pairs (user_low_id, user_high_id, conversation_id)` enforces `user_low_id < user_high_id` so two users always share one unique DM conversation.

### 1.4 `messages`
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

- **Content-Type:** `application/json; charset=utf-8`
- **Authentication:** `Authorization: Bearer <access_token>` on protected endpoints.
- **Logging Policy:** Never log passwords, raw tokens, or `Authorization` headers.
- **Standard Error Shape:** `{"error": {"code": "string", "message": "string"}}`

### 2.1 Health & Auth
- **`GET /healthz`** -> `200 OK` `{"status":"ok"}`
- **`POST /v1/auth/register`**
  - Request: `{"username": "alice", "password": "..."}`
  - `201 Created`:
    ```json
    {
      "user": {
        "id": "550e8400-e29b-41d4-a716-446655440000",
        "username": "alice",
        "created_at": "2026-11-26T16:30:00Z"
      },
      "access_token": "<jwt>",
      "expires_in": 604800
    }
    ```
  - Errors: `400` (`invalid_input`), `409` (`username_taken`).
- **`POST /v1/auth/login`**
  - Request: `{"username": "alice", "password": "..."}`
  - `200 OK`: Same payload as `/v1/auth/register`.
  - Errors: `401` (`invalid_credentials`).

### 2.2 Conversation & Message Endpoints (Bearer Auth Required)
- **`GET /v1/conversations`** -> returns Global Chat and all DMs for the authenticated user (`{"conversations": [...]}`).
- **`POST /v1/dms`** -> body `{"username": "bob"}` -> atomically resolves or creates the 1-to-1 DM (`200 OK`, `404 user_not_found`, `400 invalid_input`).
- **`GET /v1/conversations/global`** -> returns Global Chat metadata.
- **`GET /v1/conversations/global/messages`** & **`GET /v1/conversations/{id}/messages`**
  - Optional query parameter `limit` (`1..100`, default `50`); DM endpoints enforce `conversation_members` membership (`403 forbidden`).
  - Returns the latest messages ordered ascending by `id`:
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
      ]
    }
    ```

---

## 3. WebSocket v1 Protocol (`/v1/ws`)

### 3.1 Upgrade & Limits
- **Endpoint:** `GET /v1/ws`
- **Authentication:** `Authorization: Bearer <access_token>` HTTP header (query-string `?token=` is forbidden).
- **Origin Check:** Enforces configured `TERMIX_ALLOWED_ORIGINS` when an `Origin` header is present.
- **Frame Limits:** Text JSON frames only, max inbound frame size `4096` bytes, trimmed text content `1..2000` characters.
- **Pump & Eviction:** Single writer goroutine per connection, `30s` ping / `60s` read deadline, bounded `64`-message outbound queue with clean eviction if full.

### 3.2 Versioned JSON Envelope
```json
{
  "v": 1,
  "type": "<event_type>",
  "request_id": "<optional-uuid>",
  "payload": {}
}
```

### 3.3 Client -> Server Events
1. **`subscribe`**: `{"conversation_id": "00000000-0000-0000-0000-000000000001"}`
2. **`message.send`**: `{"conversation_id": "00000000-0000-0000-0000-000000000001", "client_msg_id": "<uuid>", "content": "hello world"}`

### 3.4 Server -> Client Events
1. **`subscribed`**: `{"conversation_id": "...", "online_count": 12}`
2. **`presence.update`**: `{"conversation_id": "...", "online_count": 13}`
3. **`message.ack`**: `{"conversation_id": "...", "client_msg_id": "...", "message_id": 101, "created_at": "..."}`
4. **`message.created`**: `{"id": 101, "conversation_id": "...", "sender_id": "...", "sender_username": "alice", "client_msg_id": "...", "content": "hello world", "created_at": "..."}`
5. **`error`**: `{"code": "invalid_payload|unauthorized|forbidden|internal_error", "message": "..."}`
