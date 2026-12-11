ALTER TABLE conversations
    DROP CONSTRAINT IF EXISTS conversations_type_check;

ALTER TABLE conversations
    ADD CONSTRAINT conversations_type_check CHECK (type IN ('global', 'dm'));

CREATE TABLE conversation_members (
    conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    joined_at       TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (conversation_id, user_id)
);

CREATE INDEX idx_conversation_members_user_id ON conversation_members (user_id);

CREATE TABLE dm_pairs (
    user_low_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    user_high_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    conversation_id UUID NOT NULL UNIQUE REFERENCES conversations(id) ON DELETE CASCADE,

    CONSTRAINT chk_dm_pairs_ordered CHECK (user_low_id < user_high_id),
    PRIMARY KEY (user_low_id, user_high_id)
);
