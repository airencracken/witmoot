CREATE TABLE reading_progress (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    topic_id INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
    post_id INTEGER NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, topic_id)
);

CREATE TRIGGER forget_deleted_user_reading_progress AFTER UPDATE OF deleted ON users
WHEN NEW.deleted
BEGIN
    DELETE FROM reading_progress WHERE user_id = NEW.id;
END;
