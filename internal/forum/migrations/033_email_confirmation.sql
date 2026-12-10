-- A member proves they own their email address before Witmoot sends them a
-- weekly digest. confirmed_email holds the address last confirmed; the
-- address is confirmed only while it equals email. email_changed_at paces
-- address changes made from the account page.
ALTER TABLE users ADD COLUMN confirmed_email TEXT NOT NULL DEFAULT '' CHECK(length(confirmed_email) <= 254);
ALTER TABLE users ADD COLUMN email_changed_at INTEGER NOT NULL DEFAULT 0 CHECK(email_changed_at >= 0);

-- One row per confirmation mail sent. Links are single use, expire, and name
-- the address they confirm. Rows are kept, even once dead, for a few days:
-- they pace how often a member, and how often any one address, is mailed.
CREATE TABLE email_confirmations (
    token_hash TEXT PRIMARY KEY CHECK(length(token_hash) = 64),
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    email TEXT NOT NULL CHECK(email <> '' AND length(email) <= 254),
    created_at INTEGER NOT NULL CHECK(created_at > 0),
    expires_at INTEGER NOT NULL CHECK(expires_at > created_at),
    used_at INTEGER CHECK(used_at IS NULL OR used_at > 0)
);
CREATE INDEX email_confirmations_user ON email_confirmations(user_id, created_at);
CREATE INDEX email_confirmations_email ON email_confirmations(email, created_at);

-- Any change of address, however it is made, drops the confirmation and
-- kills every link still waiting, in the same statement. The rows stay, so
-- changing address never resets the sending limits.
CREATE TRIGGER email_change_clears_confirmation AFTER UPDATE OF email ON users
WHEN NEW.email IS NOT OLD.email BEGIN
    UPDATE users SET confirmed_email = '' WHERE id = NEW.id;
    UPDATE email_confirmations SET used_at = max(created_at, CAST(strftime('%s', 'now') AS INTEGER))
    WHERE user_id = NEW.id AND used_at IS NULL;
END;
