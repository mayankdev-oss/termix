DROP TABLE IF EXISTS dm_pairs;
DROP TABLE IF EXISTS conversation_members;

DELETE FROM conversations WHERE type = 'dm';

ALTER TABLE conversations
    DROP CONSTRAINT IF EXISTS conversations_type_check;

ALTER TABLE conversations
    ADD CONSTRAINT conversations_type_check CHECK (type IN ('global'));
