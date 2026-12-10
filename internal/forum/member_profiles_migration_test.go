// SPDX-License-Identifier: AGPL-3.0-or-later
package forum

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestMemberProfileMigrationPreservesAccounts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "witmoot.db")
	before, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { before.Close() })
	for i, migration := range migrationFiles[:18] {
		body, err := migrations.ReadFile("migrations/" + migration)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := before.Exec(string(body) + fmt.Sprintf("; PRAGMA user_version=%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	const id, beforeName, beforeHash = 1, "alice", "test-account-password-hash"
	if _, err := before.Exec("INSERT INTO users(id,username,password_hash,role,created_at) VALUES(?,?,?,'member',1)", id, beforeName, beforeHash); err != nil {
		t.Fatal(err)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { upgraded.Close() })
	var name, hash string
	if err := upgraded.db.QueryRow("SELECT username,password_hash FROM users WHERE id=?", id).Scan(&name, &hash); err != nil || name != beforeName || hash != beforeHash {
		t.Fatal("upgrade changed account identity", name, err)
	}
	p, err := upgraded.MemberProfile(ctx, id)
	if err != nil || p.Username != "alice" || p.Biography.Name != "" || p.Biography.Bio != "" || len(p.Biography.Links) != 0 {
		t.Fatal("upgrade populated optional profile fields", p, err)
	}
	var profiles int
	if err = upgraded.db.QueryRow("SELECT count(*) FROM member_profiles").Scan(&profiles); err != nil || profiles != 0 {
		t.Fatal("upgrade created unwanted biographies", profiles, err)
	}
}
