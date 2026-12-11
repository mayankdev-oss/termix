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

-- name: GetDMConversationByPair :one
SELECT c.id, c.type, c.name, c.created_at
FROM dm_pairs dp
JOIN conversations c ON c.id = dp.conversation_id
WHERE dp.user_low_id = $1 AND dp.user_high_id = $2;

-- name: InsertDMPair :execrows
INSERT INTO dm_pairs (user_low_id, user_high_id, conversation_id)
VALUES ($1, $2, $3)
ON CONFLICT (user_low_id, user_high_id) DO NOTHING;

-- name: AddConversationMember :exec
INSERT INTO conversation_members (conversation_id, user_id)
VALUES ($1, $2)
ON CONFLICT (conversation_id, user_id) DO NOTHING;

-- name: IsConversationMember :one
SELECT EXISTS (
    SELECT 1
    FROM conversation_members
    WHERE conversation_id = $1 AND user_id = $2
);

-- name: ListConversationMemberIDs :many
SELECT user_id
FROM conversation_members
WHERE conversation_id = $1;

-- name: ListUserDMConversations :many
SELECT
    c.id,
    c.type,
    c.name,
    c.created_at,
    u.id AS peer_user_id,
    u.username AS peer_username
FROM conversation_members self_m
JOIN conversations c ON c.id = self_m.conversation_id
JOIN conversation_members peer_m ON peer_m.conversation_id = c.id AND peer_m.user_id <> self_m.user_id
JOIN users u ON u.id = peer_m.user_id
WHERE self_m.user_id = $1 AND c.type = 'dm'
ORDER BY c.created_at DESC;
