-- A member proves they own their email address before Witmoot sends them a
-- weekly digest. confirmed_email holds the address last confirmed; the
-- address is confirmed only while it equals email.
ALTER TABLE users ADD COLUMN confirmed_email TEXT NOT NULL DEFAULT '' CHECK(length(confirmed_email) <= 254);

-- One row per confirmation mail sent. Links are single use, expire, and name
-- the address they confirm. Rows also pace how often a member can ask again.
CREATE TABLE email_confirmations (
    token_hash TEXT PRIMARY KEY CHECK(length(token_hash) = 64),
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    email TEXT NOT NULL CHECK(email <> '' AND length(email) <= 254),
    created_at INTEGER NOT NULL CHECK(created_at > 0),
    expires_at INTEGER NOT NULL CHECK(expires_at > created_at),
    used_at INTEGER CHECK(used_at IS NULL OR used_at > 0)
);
CREATE INDEX email_confirmations_user ON email_confirmations(user_id, created_at);

-- Any change of address, however it is made, drops the confirmation and
-- every link still waiting, in the same statement.
CREATE TRIGGER email_change_clears_confirmation AFTER UPDATE OF email ON users
WHEN NEW.email IS NOT OLD.email BEGIN
    UPDATE users SET confirmed_email = '' WHERE id = NEW.id;
    DELETE FROM email_confirmations WHERE user_id = NEW.id;
END;
