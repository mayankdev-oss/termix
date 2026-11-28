-- name: InsertMessage :one
INSERT INTO messages (conversation_id, sender_id, client_msg_id, content)
VALUES ($1, $2, $3, $4)
ON CONFLICT (conversation_id, sender_id, client_msg_id) DO NOTHING
RETURNING id, conversation_id, sender_id, client_msg_id, content, created_at;

-- name: GetMessageByClientID :one
SELECT
    m.id,
    m.conversation_id,
    m.sender_id,
    u.username AS sender_username,
    m.client_msg_id,
    m.content,
    m.created_at
FROM messages m
JOIN users u ON u.id = m.sender_id
WHERE m.conversation_id = $1
  AND m.sender_id = $2
  AND m.client_msg_id = $3;

-- name: ListLatestMessages :many
SELECT
    m.id,
    m.conversation_id,
    m.sender_id,
    u.username AS sender_username,
    m.client_msg_id,
    m.content,
    m.created_at
FROM messages m
JOIN users u ON u.id = m.sender_id
WHERE m.conversation_id = $1
ORDER BY m.id DESC
LIMIT $2;

-- name: ListMessagesBefore :many
SELECT
    m.id,
    m.conversation_id,
    m.sender_id,
    u.username AS sender_username,
    m.client_msg_id,
    m.content,
    m.created_at
FROM messages m
JOIN users u ON u.id = m.sender_id
WHERE m.conversation_id = $1
  AND m.id < $2
ORDER BY m.id DESC
LIMIT $3;

-- name: ListMessagesAfter :many
SELECT
    m.id,
    m.conversation_id,
    m.sender_id,
    u.username AS sender_username,
    m.client_msg_id,
    m.content,
    m.created_at
FROM messages m
JOIN users u ON u.id = m.sender_id
WHERE m.conversation_id = $1
  AND m.id > $2
ORDER BY m.id ASC
LIMIT $3;
