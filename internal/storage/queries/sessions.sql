-- name: CreateSession :one
INSERT INTO sessions (user_id, refresh_token_hash, expires_at)
VALUES ($1, $2, $3)
RETURNING id, user_id, refresh_token_hash, expires_at, revoked_at, created_at;

-- name: GetSessionByTokenHash :one
SELECT id, user_id, refresh_token_hash, expires_at, revoked_at, created_at
FROM sessions
WHERE refresh_token_hash = $1;

-- name: RevokeSessionByID :execrows
UPDATE sessions
SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: RevokeSessionByTokenHashForUser :execrows
UPDATE sessions
SET revoked_at = now()
WHERE refresh_token_hash = $1 AND user_id = $2 AND revoked_at IS NULL;

-- name: RevokeAllUserSessions :exec
UPDATE sessions
SET revoked_at = now()
WHERE user_id = $1 AND revoked_at IS NULL;
