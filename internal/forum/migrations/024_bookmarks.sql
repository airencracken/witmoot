CREATE TABLE IF NOT EXISTS reading_bookmarks (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    topic_id INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
    post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    saved_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, topic_id)
);

CREATE TRIGGER IF NOT EXISTS forget_deleted_user_bookmarks AFTER UPDATE OF deleted ON users
WHEN NEW.deleted
BEGIN
    DELETE FROM reading_bookmarks WHERE user_id = NEW.id;
END;
