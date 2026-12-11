# Termix

Minimal, terminal-native real-time Global Chat & 1-to-1 DMs built in Go with PostgreSQL, WebSockets, and Bubble Tea.

## Install & Run (Zero Setup)

```bash
go install github.com/mayankdev-oss/termix/cmd/termix@latest
termix
```

On first run, enter a username (`3–32` chars) and password (`8+` chars) on the **Create Account** screen and press `Enter` to join Global Chat. Your session is saved locally in `os.UserConfigDir()/termix/session.json` (`0600` permissions) and resumes automatically on future launches.

To connect to a custom or local server instead of the default hosted instance (`https://termix-chat.fly.dev`):

```bash
termix --server http://localhost:8080
# or set TERMIX_SERVER_URL=http://localhost:8080
```

## Controls & Commands

- **Auth Screen (defaults to Create Account on first run):** `Tab` next field · `Enter` submit · `Ctrl+T` toggle Create Account / Sign In · `Esc` / `Ctrl+C` quit
- **Chat Screen:** `Enter` send message · `PgUp` / `PgDn` (or `Ctrl+U` / `Ctrl+D`) scroll · `/dm <username>` open 1-to-1 DM · `/global` return to Global Chat · `/dms` list active DMs · `/logout` clear session · `/quit` / `Esc` / `Ctrl+C` exit

## Features
- **Single-node Go server (`cmd/server`):** Standard-library `net/http`, structured `log/slog` JSON logs with secret redaction, automatic embedded SQL migrations (`migrations/`), `pgx/v5` + `sqlc` persistence, and graceful shutdown.
- **Auth:** Argon2id password hashing and 7-day HS256 JWT bearer tokens (`POST /v1/auth/register`, `POST /v1/auth/login`).
- **Real-time Global Chat (`GET /v1/ws`):** `coder/websocket` hub with `Authorization: Bearer` upgrade auth, bounded per-client send queues, single-writer pumps, slow-client eviction, idempotent persistence (`client_msg_id`), and text-only `1..2000` character limits.
- **Pure-Go Terminal Client (`cmd/termix`):** Compiles cleanly with `CGO_ENABLED=0` across Linux, macOS, and Windows; loads the latest 50 messages and reconnects with exponential backoff.

## Self-Hosting (Local or Fly.io)

1. **Start PostgreSQL:**
   ```bash
   docker compose up -d --wait
   ```

2. **Configure and run the server:**
   ```bash
   cp .env.example .env
   set -a && source .env && set +a
   go run ./cmd/server
   ```

   Required environment variables:
   - `TERMIX_DATABASE_URL` (e.g. `postgres://termix:termix@localhost:5432/termix?sslmode=disable`)
   - `TERMIX_JWT_SECRET` (at least 32 bytes)

   Optional environment variables: `TERMIX_HTTP_ADDR` (`:8080`), `TERMIX_ACCESS_TOKEN_TTL` (`168h`), `TERMIX_ALLOWED_ORIGINS`, `TERMIX_LOG_LEVEL` (`info`), `TERMIX_SHUTDOWN_TIMEOUT` (`10s`).

3. **Or build binaries from source:**
   ```bash
   make build        # builds bin/termix-server and CGO_ENABLED=0 bin/termix
   make build-cli    # builds pure-Go CLI only
   ```

## Testing & Verification

```bash
make check   # runs gofmt check, go vet ./..., and go test -race ./...
```

To include live PostgreSQL repository integration tests in `internal/storage`:

```bash
TERMIX_TEST_DATABASE_URL="postgres://termix:termix@localhost:5432/termix?sslmode=disable" go test -race ./internal/storage
```

## Documentation
- [Architecture & ADRs](docs/architecture.md)
- [Database Schema, REST API & WebSocket v1 Protocol](docs/protocol.md)
