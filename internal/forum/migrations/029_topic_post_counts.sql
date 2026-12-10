-- Each conversation keeps its post count, removed posts included, so board
-- totals and reply counts read one row per conversation instead of counting
-- every post on each page view.
ALTER TABLE topics ADD COLUMN post_count INTEGER NOT NULL DEFAULT 0 CHECK(post_count >= 0);
UPDATE topics SET post_count = (SELECT count(*) FROM posts WHERE posts.topic_id = topics.id);

CREATE TRIGGER topic_post_count_added AFTER INSERT ON posts BEGIN
    UPDATE topics SET post_count = post_count + 1 WHERE id = NEW.topic_id;
END;
CREATE TRIGGER topic_post_count_removed AFTER DELETE ON posts BEGIN
    UPDATE topics SET post_count = post_count - 1 WHERE id = OLD.topic_id;
END;
CREATE TRIGGER topic_post_count_moved AFTER UPDATE OF topic_id ON posts
WHEN NEW.topic_id IS NOT OLD.topic_id BEGIN
    UPDATE topics SET post_count = post_count - 1 WHERE id = OLD.topic_id;
    UPDATE topics SET post_count = post_count + 1 WHERE id = NEW.topic_id;
END;
