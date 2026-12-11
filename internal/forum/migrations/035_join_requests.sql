-- Requests to join (comfylib join). A pending account is a users row whose
-- join_nonce is set: it can do nothing until an owner approves it, which
-- clears the nonce. The request columns stay after approval as the record of
-- how the account joined. Existing accounts stay ordinary members.
ALTER TABLE users ADD COLUMN join_nonce TEXT
  CHECK (join_nonce IS NULL OR (length(join_nonce) = 32 AND join_nonce NOT GLOB '*[^0-9a-f]*'));
ALTER TABLE users ADD COLUMN join_requested_at INTEGER;
ALTER TABLE users ADD COLUMN join_message TEXT NOT NULL DEFAULT '' CHECK (length(join_message) <= 500);
ALTER TABLE users ADD COLUMN join_via TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN join_approved_at INTEGER;
ALTER TABLE users ADD COLUMN join_approved_by INTEGER REFERENCES users(id) ON DELETE SET NULL;
CREATE INDEX users_join_pending ON users(join_requested_at) WHERE join_nonce IS NOT NULL;

-- Private can let people ask to join; Open can make new accounts wait for an
-- owner. Both start off, so an upgrade changes nobody's sign-up.
ALTER TABLE settings ADD COLUMN join_requests INTEGER NOT NULL DEFAULT 0 CHECK (join_requests IN (0, 1));
ALTER TABLE settings ADD COLUMN approve_open INTEGER NOT NULL DEFAULT 0 CHECK (approve_open IN (0, 1));
-- The owners' limits: requests that may wait at once, and requests one
-- visitor may send an hour.
ALTER TABLE settings ADD COLUMN join_waiting_limit INTEGER NOT NULL DEFAULT 50 CHECK (join_waiting_limit BETWEEN 1 AND 1000);
ALTER TABLE settings ADD COLUMN join_hourly_limit INTEGER NOT NULL DEFAULT 5 CHECK (join_hourly_limit BETWEEN 1 AND 60);
-- Signs the short-lived waiting tickets pending accounts carry.
ALTER TABLE settings ADD COLUMN join_secret TEXT NOT NULL DEFAULT '' CHECK (join_secret = '' OR length(join_secret) = 64);
UPDATE settings SET join_secret = lower(hex(randomblob(32))) WHERE id = 1;
