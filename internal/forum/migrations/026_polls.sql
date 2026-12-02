CREATE TABLE topic_polls (
    topic_id INTEGER PRIMARY KEY REFERENCES topics(id) ON DELETE CASCADE,
    post_id INTEGER NOT NULL UNIQUE REFERENCES posts(id) ON DELETE CASCADE,
    question TEXT NOT NULL CHECK(length(question) BETWEEN 1 AND 160),
    closed INTEGER NOT NULL DEFAULT 0 CHECK(closed IN (0,1))
);

CREATE TABLE poll_choices (
    topic_id INTEGER NOT NULL REFERENCES topic_polls(topic_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK(position BETWEEN 1 AND 8),
    label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 120),
    PRIMARY KEY(topic_id, position)
);

CREATE TABLE poll_votes (
    topic_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    choice INTEGER NOT NULL,
    PRIMARY KEY(topic_id, user_id),
    FOREIGN KEY(topic_id, choice) REFERENCES poll_choices(topic_id, position) ON DELETE CASCADE
);

CREATE TRIGGER forget_deleted_member_polls AFTER UPDATE OF deleted ON users
WHEN NEW.deleted BEGIN
    DELETE FROM poll_votes WHERE user_id=NEW.id;
    DELETE FROM topic_polls WHERE post_id IN (SELECT id FROM posts WHERE author_id=NEW.id);
END;

CREATE TRIGGER remove_poll_with_opening_post AFTER UPDATE OF removed ON posts
WHEN NEW.removed BEGIN
    DELETE FROM topic_polls WHERE post_id=NEW.id;
END;
