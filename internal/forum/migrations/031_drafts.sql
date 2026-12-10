-- One private draft per member per conversation (a reply) and per board (a
-- new conversation). Drafts go with the conversation or board, and with the
-- account.
CREATE TABLE drafts (
    id INTEGER PRIMARY KEY,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    topic_id INTEGER REFERENCES topics(id) ON DELETE CASCADE,
    board_id INTEGER REFERENCES boards(id) ON DELETE CASCADE,
    title TEXT NOT NULL DEFAULT '' CHECK(length(title) <= 160 AND (title = '' OR topic_id IS NULL)),
    body TEXT NOT NULL DEFAULT '' CHECK(length(body) <= 20000),
    updated_at INTEGER NOT NULL CHECK(updated_at > 0),
    CHECK((topic_id IS NULL) != (board_id IS NULL)),
    CHECK(title != '' OR body != '')
);
CREATE UNIQUE INDEX drafts_reply ON drafts(user_id, topic_id) WHERE topic_id IS NOT NULL;
CREATE UNIQUE INDEX drafts_conversation ON drafts(user_id, board_id) WHERE board_id IS NOT NULL;
CREATE INDEX drafts_age ON drafts(updated_at);

CREATE TRIGGER forget_deleted_member_drafts AFTER UPDATE OF deleted ON users
WHEN NEW.deleted BEGIN
    DELETE FROM drafts WHERE user_id = NEW.id;
END;
