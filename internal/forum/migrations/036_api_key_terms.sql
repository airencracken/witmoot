-- What each key's owner approved. Terms 1 is unread replies and mentions
-- alone, the wording every key made before this had; those keys cannot search
-- until their owner connects again or makes a new one.
ALTER TABLE api_keys ADD COLUMN terms INTEGER NOT NULL DEFAULT 1 CHECK(terms >= 1);
