-- Polls gain multiple choice, up to ten choices and an optional closing time.
-- Votes become one row per member and choice; a trigger keeps single-choice
-- polls to one row per member. Conversations can also carry an event that
-- members answer Yes, Maybe or No.

DROP TRIGGER forget_deleted_member_polls;
DROP TRIGGER remove_poll_with_opening_post;

ALTER TABLE topic_polls ADD COLUMN multiple INTEGER NOT NULL DEFAULT 0 CHECK(multiple IN (0,1));
ALTER TABLE topic_polls ADD COLUMN closes_at INTEGER CHECK(closes_at IS NULL OR closes_at > 0);

CREATE TABLE previous_poll_votes AS SELECT topic_id, user_id, choice FROM poll_votes;
DROP TABLE poll_votes;
CREATE TABLE previous_poll_choices AS SELECT topic_id, position, label FROM poll_choices;
DROP TABLE poll_choices;

CREATE TABLE poll_choices (
    topic_id INTEGER NOT NULL REFERENCES topic_polls(topic_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK(position BETWEEN 1 AND 10),
    label TEXT NOT NULL CHECK(length(label) BETWEEN 1 AND 120),
    PRIMARY KEY(topic_id, position)
);
INSERT INTO poll_choices(topic_id, position, label) SELECT topic_id, position, label FROM previous_poll_choices;

CREATE TABLE poll_votes (
    topic_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    choice INTEGER NOT NULL,
    PRIMARY KEY(topic_id, user_id, choice),
    FOREIGN KEY(topic_id, choice) REFERENCES poll_choices(topic_id, position) ON DELETE CASCADE
);
INSERT INTO poll_votes(topic_id, user_id, choice) SELECT topic_id, user_id, choice FROM previous_poll_votes;
DROP TABLE previous_poll_votes;
DROP TABLE previous_poll_choices;

CREATE TRIGGER single_choice_poll_votes BEFORE INSERT ON poll_votes
WHEN (SELECT multiple FROM topic_polls WHERE topic_id=NEW.topic_id)=0
 AND EXISTS (SELECT 1 FROM poll_votes WHERE topic_id=NEW.topic_id AND user_id=NEW.user_id)
BEGIN
    SELECT RAISE(ABORT, 'single-choice poll already has a vote from this member');
END;

CREATE TABLE topic_events (
    topic_id INTEGER PRIMARY KEY REFERENCES topics(id) ON DELETE CASCADE,
    post_id INTEGER NOT NULL UNIQUE REFERENCES posts(id) ON DELETE CASCADE,
    starts_at INTEGER NOT NULL CHECK(starts_at > 0),
    place TEXT NOT NULL DEFAULT '' CHECK(length(place) <= 160),
    respond_by INTEGER CHECK(respond_by IS NULL OR (respond_by > 0 AND respond_by <= starts_at))
);

CREATE TABLE event_responses (
    topic_id INTEGER NOT NULL REFERENCES topic_events(topic_id) ON DELETE CASCADE,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    answer TEXT NOT NULL CHECK(answer IN ('yes','maybe','no')),
    guests INTEGER NOT NULL DEFAULT 0 CHECK(guests BETWEEN 0 AND 10 AND (answer='yes' OR guests=0)),
    PRIMARY KEY(topic_id, user_id)
);

CREATE TRIGGER forget_deleted_member_polls AFTER UPDATE OF deleted ON users
WHEN NEW.deleted BEGIN
    DELETE FROM poll_votes WHERE user_id=NEW.id;
    DELETE FROM topic_polls WHERE post_id IN (SELECT id FROM posts WHERE author_id=NEW.id);
    DELETE FROM event_responses WHERE user_id=NEW.id;
    DELETE FROM topic_events WHERE post_id IN (SELECT id FROM posts WHERE author_id=NEW.id);
END;

CREATE TRIGGER remove_poll_with_opening_post AFTER UPDATE OF removed ON posts
WHEN NEW.removed BEGIN
    DELETE FROM topic_polls WHERE post_id=NEW.id;
    DELETE FROM topic_events WHERE post_id=NEW.id;
END;
