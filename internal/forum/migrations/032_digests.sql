-- Opt-in weekly email digests, sent at a day and hour the member picks in
-- their own time zone.
ALTER TABLE users ADD COLUMN digest_enabled INTEGER NOT NULL DEFAULT 0 CHECK(digest_enabled IN (0,1));
-- 1 is Monday through 7, Sunday, as in ISO 8601.
ALTER TABLE users ADD COLUMN digest_day INTEGER NOT NULL DEFAULT 1 CHECK(digest_day BETWEEN 1 AND 7);
ALTER TABLE users ADD COLUMN digest_hour INTEGER NOT NULL DEFAULT 8 CHECK(digest_hour BETWEEN 0 AND 23);
-- A digest is only due for a slot after the member turned digests on, so
-- turning them on midweek does not send at once.
ALTER TABLE users ADD COLUMN digest_since INTEGER NOT NULL DEFAULT 0 CHECK(digest_since >= 0);

-- One row per member per week, claimed before sending, so a week's digest
-- goes at most once even when several workers or restarts overlap.
CREATE TABLE digest_sends (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    week TEXT NOT NULL CHECK(length(week) = 8 AND week GLOB '[0-9][0-9][0-9][0-9]-W[0-5][0-9]'),
    claimed_at INTEGER NOT NULL CHECK(claimed_at > 0),
    items INTEGER CHECK(items IS NULL OR items >= 0),
    PRIMARY KEY(user_id, week)
);

-- Signs unsubscribe links, so one click turns digests off without signing in.
ALTER TABLE settings ADD COLUMN digest_key TEXT NOT NULL DEFAULT '' CHECK(digest_key = '' OR length(digest_key) = 64);
UPDATE settings SET digest_key = lower(hex(randomblob(32)));
