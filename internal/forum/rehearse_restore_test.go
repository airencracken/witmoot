// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRestoreRehearsalMigratesAndRequiresConnectionKey(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	user := testMember(t, s, "rory")
	if _, err := s.CreateTopic(ctx, 1, user, "A private thread", "A private post.", AudienceMembers); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	key := bytes.Repeat([]byte{42}, 32)
	server := "https://images.example.org"
	cipher, err := imageCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, cipher.NonceSize())
	sealed := cipher.Seal(nonce, nonce, []byte("test-token"), []byte(fmt.Sprintf("%d:%s", user, server)))
	if err := s.ConnectImages(ctx, user, Connection{Server: server, Username: "rory", Token: sealed}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "imvault.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "snapshot")
	if err := s.AutomaticSnapshot(ctx, data, dest, 20<<20); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dest, "witmoot.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`DROP TRIGGER forget_deleted_member_polls; DROP TRIGGER remove_poll_with_opening_post;
DROP TRIGGER single_choice_poll_votes; DROP TABLE event_responses; DROP TABLE topic_events;
DROP TABLE poll_votes; DROP TABLE poll_choices; DROP TABLE topic_polls;
DROP TRIGGER topic_post_count_added; DROP TRIGGER topic_post_count_removed; DROP TRIGGER topic_post_count_moved;
ALTER TABLE topics DROP COLUMN post_count;
` + laterSchema + `PRAGMA user_version=25`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	if err := RehearseRestore(ctx, path, scratch, 20<<20); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(original, after) {
		t.Fatal("original snapshot changed", err)
	}
	if err := os.Remove(filepath.Join(dest, "imvault.key")); err != nil {
		t.Fatal(err)
	}
	if err := RehearseRestore(ctx, path, scratch, 20<<20); err == nil {
		t.Fatal("accepted a snapshot with unreadable encrypted connections")
	}
	if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
		t.Fatal("scratch directory retained sensitive data", files, err)
	}
}

// laterSchema undoes the migrations after 029, so a snapshot can stand in
// for one taken at an older schema.
const laterSchema = `DROP INDEX users_join_pending;
ALTER TABLE users DROP COLUMN join_nonce; ALTER TABLE users DROP COLUMN join_requested_at;
ALTER TABLE users DROP COLUMN join_message; ALTER TABLE users DROP COLUMN join_via;
ALTER TABLE users DROP COLUMN join_approved_at; ALTER TABLE users DROP COLUMN join_approved_by;
ALTER TABLE settings DROP COLUMN join_requests; ALTER TABLE settings DROP COLUMN approve_open;
ALTER TABLE settings DROP COLUMN join_waiting_limit; ALTER TABLE settings DROP COLUMN join_hourly_limit;
ALTER TABLE settings DROP COLUMN join_secret;
DROP TRIGGER forget_deleted_member_mentions; DROP TRIGGER remove_mentions_with_post;
DROP TABLE mentions; ALTER TABLE users DROP COLUMN mentions_enabled;
DROP TRIGGER forget_deleted_member_drafts; DROP TABLE drafts;
DROP TABLE digest_sends;
ALTER TABLE settings DROP COLUMN digest_key; ALTER TABLE users DROP COLUMN digest_since;
ALTER TABLE users DROP COLUMN digest_hour; ALTER TABLE users DROP COLUMN digest_day;
ALTER TABLE users DROP COLUMN digest_enabled;
DROP TRIGGER email_change_clears_confirmation; DROP TABLE email_confirmations;
ALTER TABLE users DROP COLUMN confirmed_email; ALTER TABLE users DROP COLUMN email_changed_at;
DROP TRIGGER forget_deleted_member_keys; DROP TABLE api_keys;
`
