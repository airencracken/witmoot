-- A mention is a row per post and mentioned member who could read the
-- conversation when the post was written. read_at stays NULL until the
-- member sees it. Members can turn new mentions off.
ALTER TABLE users ADD COLUMN mentions_enabled INTEGER NOT NULL DEFAULT 1 CHECK(mentions_enabled IN (0, 1));

CREATE TABLE mentions (
    post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    topic_id INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    read_at INTEGER CHECK(read_at IS NULL OR read_at > 0),
    PRIMARY KEY(user_id, post_id)
);
CREATE INDEX mentions_post ON mentions(post_id);
CREATE INDEX mentions_unread ON mentions(user_id, post_id) WHERE read_at IS NULL;

CREATE TRIGGER forget_deleted_member_mentions AFTER UPDATE OF deleted ON users
WHEN NEW.deleted BEGIN
    DELETE FROM mentions WHERE user_id = NEW.id;
END;

CREATE TRIGGER remove_mentions_with_post AFTER UPDATE OF removed ON posts
WHEN NEW.removed BEGIN
    DELETE FROM mentions WHERE post_id = NEW.id;
END;
