-- Personal API keys. Each holds a list of scopes from the app's declared set
-- (comfylib apiscope); the first and only scope is "read". Only a digest of
-- the key is stored.
CREATE TABLE api_keys (
    id INTEGER PRIMARY KEY,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 60),
    prefix TEXT NOT NULL UNIQUE CHECK(length(prefix) = 12),
    key_hash TEXT NOT NULL CHECK(length(key_hash) = 64),
    scopes TEXT NOT NULL CHECK(scopes <> ''),
    created_at INTEGER NOT NULL CHECK(created_at > 0),
    last_used_at INTEGER CHECK(last_used_at IS NULL OR last_used_at > 0)
);
CREATE INDEX api_keys_user ON api_keys(user_id, id);

CREATE TRIGGER forget_deleted_member_keys AFTER UPDATE OF deleted ON users
WHEN NEW.deleted BEGIN
    DELETE FROM api_keys WHERE user_id = NEW.id;
END;
