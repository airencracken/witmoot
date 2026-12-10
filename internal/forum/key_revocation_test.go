// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/token"
)

func keyCount(t *testing.T, f accessFixture, user *User) int {
	t.Helper()
	n, err := f.app.store.apiKeyCount(t.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// withPassword gives the reader a real password and signs them in.
func withPassword(t *testing.T, f accessFixture) *testClient {
	t.Helper()
	hash, err := HashPassword("a long test password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.store.db.Exec("UPDATE users SET password_hash=? WHERE id=?", hash, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	return sessionClient(t, f.app, f.reader)
}

func TestAPIKeysSurviveTheMembersOwnPasswordChange(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	key := apiKeyFor(t, f, f.reader)
	apiKeyFor(t, f, f.reader)
	w := reader.post("/account/password", url.Values{"current_password": {"a long test password"}, "password": {"another long test password"}, "confirm_password": {"another long test password"}})
	requireStatus(t, w, http.StatusSeeOther)
	if keyCount(t, f, f.reader) != 2 {
		t.Fatal("a voluntary password change revoked keys")
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusOK)
	page := reader.request("GET", "/account?saved=password", nil, nil).Body.String()
	if !strings.Contains(page, `2 API keys still work. <a href="#account-api-keys">Review or revoke your API keys</a>.`) {
		t.Fatalf("no notice about remaining keys:\n%s", page)
	}
}

func TestPasswordResetsRevokeAPIKeys(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	// A reset link.
	key := apiKeyFor(t, f, f.reader)
	code, hash := token.New()
	if err := s.CreateAuthToken(ctx, f.reader.ID, TokenPasswordReset, hash, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/reset/"+code, nil, nil)
	requireStatus(t, guest.post("/reset/"+code, url.Values{"password": {"a fresh long password"}, "confirm_password": {"a fresh long password"}}), http.StatusSeeOther)
	if keyCount(t, f, f.reader) != 0 {
		t.Fatal("a reset link left API keys working")
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
	// An operator's reset from the command line or admin terminal.
	apiKeyFor(t, f, f.reader)
	if err := s.SetPassword(ctx, f.reader.ID, "unused-hash"); err != nil {
		t.Fatal(err)
	}
	if keyCount(t, f, f.reader) != 0 {
		t.Fatal("an operator reset left API keys working")
	}
}

// Ending sessions and revoking keys happen in one transaction: if the keys
// cannot go, nothing changes.
func TestPasswordResetRevokesKeysAtomically(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	apiKeyFor(t, f, f.reader)
	if _, err := s.db.Exec("INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)", strings.Repeat("d", 64), f.reader.ID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_key_revoke BEFORE DELETE ON api_keys BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPassword(ctx, f.reader.ID, "new-hash"); err == nil {
		t.Fatal("the reset succeeded although its keys stayed")
	}
	var password string
	var sessions int
	if err := s.db.QueryRow("SELECT password_hash, (SELECT count(*) FROM sessions WHERE user_id=users.id) FROM users WHERE id=?", f.reader.ID).Scan(&password, &sessions); err != nil {
		t.Fatal(err)
	}
	if password == "new-hash" || sessions != 1 || keyCount(t, f, f.reader) != 1 {
		t.Fatalf("a failed reset changed things: password %q, %d sessions, %d keys", password, sessions, keyCount(t, f, f.reader))
	}
	// The same holds for a reset link, which also stays unspent.
	code, hash := token.New()
	if err := s.CreateAuthToken(ctx, f.reader.ID, TokenPasswordReset, hash, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetPassword(ctx, token.Hash(code), "link-hash", time.Now()); err == nil {
		t.Fatal("the reset link worked although its keys stayed")
	}
	if err := s.db.QueryRow("SELECT password_hash, (SELECT count(*) FROM sessions WHERE user_id=users.id) FROM users WHERE id=?", f.reader.ID).Scan(&password, &sessions); err != nil {
		t.Fatal(err)
	}
	if password == "link-hash" || sessions != 1 || keyCount(t, f, f.reader) != 1 {
		t.Fatalf("a failed reset link changed things: password %q, %d sessions, %d keys", password, sessions, keyCount(t, f, f.reader))
	}
	if _, err := s.AuthTokenValid(ctx, token.Hash(code), TokenPasswordReset, time.Now()); err != nil {
		t.Fatalf("a failed reset spent its link: %v", err)
	}
}

func TestSuspensionAndDeletionRevokeAPIKeys(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	key := apiKeyFor(t, f, f.reader)
	var revision int64
	if err := s.db.QueryRow("SELECT suspension_revision FROM users WHERE id=?", f.reader.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeMember(ctx, f.owner.ID, f.reader.ID, revision, "suspend", "reader"); err != nil {
		t.Fatal(err)
	}
	if keyCount(t, f, f.reader) != 0 {
		t.Fatal("suspension left API keys")
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
	// Restoring the member does not bring keys back.
	if err := s.ChangeMember(ctx, f.owner.ID, f.reader.ID, revision+1, "restore", "reader"); err != nil {
		t.Fatal(err)
	}
	if keyCount(t, f, f.reader) != 0 {
		t.Fatal("restoring brought keys back")
	}
	apiKeyFor(t, f, f.writer)
	if _, err := s.db.Exec("UPDATE users SET deleted=1, suspended=1, password_hash='', email='', can_invite=0 WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if keyCount(t, f, f.writer) != 0 {
		t.Fatal("deleting the account left API keys")
	}
}

// An owner-issued reset link, copied or emailed, revokes keys when redeemed.
func TestOwnerIssuedResetRevokesAPIKeys(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	key := apiKeyFor(t, f, f.reader)
	owner := sessionClient(t, f.app, f.owner)
	owner.request("GET", "/members", nil, nil)
	w := owner.post(fmt.Sprintf("/members/%d/reset", f.reader.ID), nil)
	match := regexp.MustCompile(`/reset/([0-9a-f]{64})`).FindStringSubmatch(w.Body.String())
	if match == nil {
		t.Fatalf("no reset link: %d", w.Code)
	}
	if keyCount(t, f, f.reader) != 1 {
		t.Fatal("issuing the link alone revoked keys")
	}
	member := sessionClient(t, f.app, nil)
	member.request("GET", "/reset/"+match[1], nil, nil)
	requireStatus(t, member.post("/reset/"+match[1], url.Values{"password": {"a fresh long password"}, "confirm_password": {"a fresh long password"}}), http.StatusSeeOther)
	if keyCount(t, f, f.reader) != 0 {
		t.Fatal("redeeming an owner-issued reset left keys")
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
}
