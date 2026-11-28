-- name: EnsureConversation :one
INSERT INTO conversations (id, type, name)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE
SET name = EXCLUDED.name
RETURNING id, type, name, created_at;

-- name: GetGlobalConversation :one
SELECT id, type, name, created_at
FROM conversations
WHERE type = 'global'
LIMIT 1;

-- name: GetConversationByID :one
SELECT id, type, name, created_at
FROM conversations
WHERE id = $1;
