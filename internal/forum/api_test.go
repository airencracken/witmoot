// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/apiscope"
	"github.com/airencracken/comfylib/apiscope/apiscopetest"
	"github.com/airencracken/comfylib/token"
)

// apiKeyFor creates a key for user directly in the store.
func apiKeyFor(t *testing.T, f accessFixture, user *User) string {
	t.Helper()
	key, err := f.app.store.createAPIKey(t.Context(), user.ID, "Test widget", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func apiGet(t *testing.T, app *App, path, key string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	return w
}

func decodeUnread(t *testing.T, w *httptest.ResponseRecorder) apiUnreadResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var out apiUnreadResponse
	decoder := json.NewDecoder(strings.NewReader(w.Body.String()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("response does not match the contract: %v\n%s", err, w.Body.String())
	}
	return out
}

// Every API route declares a scope and enforces it through the real
// middleware, and nothing under the prefix is registered outside the router.
func TestAPIRoutesDeclareTheirScopes(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	router := f.app.apiRoutes()
	n := 0
	apiscopetest.Coverage(t, router, func(t testing.TB, method, path string, grant apiscope.Grant) *http.Response {
		key := ""
		if grant.Valid() {
			if grant.Empty() {
				return nil // the schema refuses a key with no scopes
			}
			n++
			full := token.NewPrefixed(apiKeyScheme)
			if _, err := f.app.store.db.Exec("INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,?,?,?,?,1)",
				f.reader.ID, fmt.Sprint("probe ", n), full.Prefix, full.Hash, grant.String()); err != nil {
				t.Fatal(err)
			}
			key = full.Full
		}
		r := httptest.NewRequest(method, path, nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		f.app.ServeHTTP(w, r)
		return w.Result()
	})
	source, err := os.ReadFile("web.go")
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, match := range regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)"`).FindAllStringSubmatch(string(source), -1) {
		patterns = append(patterns, match[1])
	}
	apiscopetest.Declared(t, router, patterns)
	if got := router.Routes(); len(got) != 3 || got[0].Pattern() != "GET /api/v1/unread" || got[0].Scope != "read" || got[1].Pattern() != "GET /api/v1/search" || got[1].Scope != "read" || got[2].Pattern() != "GET /api/v1/shared" || got[2].Scope != "read" {
		t.Fatalf("API routes: %+v", got)
	}
}

func TestAPIUnreadContract(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	f.app.config.BaseURL = "https://forum.example"
	if err := s.saveReadingProgress(ctx, f.reader, f.topicID, f.postID); err != nil {
		t.Fatal(err)
	}
	for i := range pageSize + 2 {
		body := fmt.Sprintf("Reply %d with a secret body", i)
		if i == 0 {
			body = "Over to you @reader, secret body"
		}
		if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, body); err != nil {
			t.Fatal(err)
		}
	}
	key := apiKeyFor(t, f, f.reader)
	w := apiGet(t, f.app, "/api/v1/unread", key)
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %q %q", ct, w.Header().Get("Cache-Control"))
	}
	if strings.Contains(w.Body.String(), "secret body") || strings.Contains(w.Body.String(), "Original message") {
		t.Fatalf("the API returned post text:\n%s", w.Body.String())
	}
	got := decodeUnread(t, w)
	if got.Page != 1 || got.NextPage != nil || got.Counts != (apiUnreadCounts{Conversations: 1, Replies: pageSize + 2, Mentions: 1}) {
		t.Fatalf("page and counts: %+v", got)
	}
	if len(got.Replies) != 1 || got.Replies[0] != (apiUnreadReply{ConversationID: f.topicID, Title: "Secret party plans", BoardID: f.boardID, Board: "Hidden planning room", Unread: pageSize + 2,
		URL: fmt.Sprintf("https://forum.example/topics/%d?page=1#post-%d", f.topicID, f.postID+1)}) {
		t.Fatalf("replies: %+v", got.Replies)
	}
	if len(got.Mentions) != 1 || got.Mentions[0].Author != "writer" || got.Mentions[0].PostID != f.postID+1 || !strings.HasPrefix(got.Mentions[0].URL, "https://forum.example/topics/") {
		t.Fatalf("mentions: %+v", got.Mentions)
	}
	if _, err := time.Parse(time.RFC3339, got.Mentions[0].CreatedAt); err != nil || !strings.HasSuffix(got.Mentions[0].CreatedAt, "Z") {
		t.Fatalf("created_at %q is not RFC 3339 UTC", got.Mentions[0].CreatedAt)
	}
	// Read mentions leave the list and the count.
	if err := s.markMentionsRead(ctx, f.reader, nil); err != nil {
		t.Fatal(err)
	}
	if got := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread", key)); len(got.Mentions) != 0 || got.Counts.Mentions != 0 {
		t.Fatalf("read mentions: %+v", got)
	}
	// Empty lists are arrays, not null.
	other := apiKeyFor(t, f, f.outsider)
	w = apiGet(t, f.app, "/api/v1/unread", other)
	if !strings.Contains(w.Body.String(), `"replies":[]`) || !strings.Contains(w.Body.String(), `"mentions":[]`) || !strings.Contains(w.Body.String(), `"next_page":null`) {
		t.Fatalf("empty response: %s", w.Body.String())
	}
}

func TestAPIUnreadPages(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	for i := range pageSize + 3 {
		topic, err := s.CreateTopic(ctx, 1, f.writer.ID, fmt.Sprintf("Chat %d", i), "Hi", AudiencePublic)
		if err != nil {
			t.Fatal(err)
		}
		var first int64
		if err := s.db.QueryRow("SELECT id FROM posts WHERE topic_id=?", topic).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if err := s.saveReadingProgress(ctx, f.reader, topic, first); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Reply(ctx, topic, f.writer.ID, "News"); err != nil {
			t.Fatal(err)
		}
	}
	key := apiKeyFor(t, f, f.reader)
	first := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread", key))
	if len(first.Replies) != pageSize || first.NextPage == nil || *first.NextPage != 2 || first.Counts.Conversations != pageSize+3 {
		t.Fatalf("first page: %d replies, next %v, counts %+v", len(first.Replies), first.NextPage, first.Counts)
	}
	second := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread?page=2", key))
	if len(second.Replies) != 3 || second.NextPage != nil || second.Page != 2 {
		t.Fatalf("second page: %+v", second)
	}
	seen := map[int64]bool{}
	for _, r := range append(first.Replies, second.Replies...) {
		if seen[r.ConversationID] {
			t.Fatalf("conversation %d on two pages", r.ConversationID)
		}
		seen[r.ConversationID] = true
	}
	for _, bad := range []string{"0", "-1", "x", "100001", "1&page=2", "1e3"} {
		w := apiGet(t, f.app, "/api/v1/unread?page="+bad, key)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error":"invalid_request"`) {
			t.Errorf("page=%s: %d %s", bad, w.Code, w.Body.String())
		}
	}
}

func TestAPIFollowsCurrentAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if err := s.saveReadingProgress(ctx, f.reader, f.topicID, f.postID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Psst @reader"); err != nil {
		t.Fatal(err)
	}
	key := apiKeyFor(t, f, f.reader)
	if got := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread", key)); len(got.Replies) != 1 || len(got.Mentions) != 1 {
		t.Fatalf("before losing access: %+v", got)
	}
	if _, err := s.db.Exec("DELETE FROM board_members WHERE board_id=? AND user_id=?", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	got := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread", key))
	if len(got.Replies) != 0 || len(got.Mentions) != 0 || got.Counts != (apiUnreadCounts{}) {
		t.Fatalf("after losing access: %+v", got)
	}
	// A personal forum shows members nothing.
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	if w := apiGet(t, f.app, "/api/v1/unread", key); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"error":"forbidden"`) {
		t.Fatalf("personal mode: %d %s", w.Code, w.Body.String())
	}
}

func TestAPIRefusesWhatIsNotAKey(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	key := apiKeyFor(t, f, f.reader)
	prefix, _ := token.SplitPrefixed(apiKeyScheme, key)
	wrongSecret := apiKeyScheme + "_" + prefix + "_" + strings.Repeat("0", token.SecretLen)
	for _, c := range []struct {
		name, key string
		headers   []string
		code      string
	}{
		{"no key", "", nil, ""},
		{"wrong secret", wrongSecret, nil, "invalid_token"},
		{"another scheme", "imv_" + strings.TrimPrefix(key, "wit_"), nil, "invalid_token"},
		{"garbage", "not-a-key", nil, "invalid_token"},
		{"too long", strings.Repeat("a", 600), nil, "invalid_token"},
		{"twice", "", []string{"Authorization", "Bearer " + key, "Authorization", "Bearer " + key}, "invalid_token"},
	} {
		w := apiGet(t, f.app, "/api/v1/unread", c.key, c.headers...)
		challenge := w.Header().Get("WWW-Authenticate")
		if w.Code != http.StatusUnauthorized || !strings.HasPrefix(challenge, `Bearer realm="witmoot"`) || (c.code != "") != strings.Contains(challenge, `error="`+c.code+`"`) {
			t.Errorf("%s: %d %q", c.name, w.Code, challenge)
		}
		if !strings.Contains(w.Body.String(), `"error":`) || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: body %q", c.name, w.Body.String())
		}
	}
	// A signed-in browser session is not an API key.
	reader := sessionClient(t, f.app, f.reader)
	if w := reader.request("GET", "/api/v1/unread", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("a session cookie reached the API: %d", w.Code)
	}
	// Unknown API paths and methods never reach a handler.
	for _, path := range []string{"/api/v1/", "/api/v1/posts", "/api/v1/unread/1", "/api/v2/unread"} {
		if w := apiGet(t, f.app, path, key); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d", path, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/unread", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusForbidden {
		t.Fatalf("DELETE /api/v1/unread: %d", w.Code)
	}
	// The key still works after all that.
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusOK)
	// A suspended member's key does not, even before anything revokes it.
	if _, err := f.app.store.db.Exec("UPDATE users SET suspended=1 WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
}

// More mentions than a page asks for another page even when replies fit.
func TestAPIUnreadPagesFollowMentions(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if err := s.saveReadingProgress(ctx, f.reader, f.topicID, f.postID); err != nil {
		t.Fatal(err)
	}
	for range pageSize + 1 {
		if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Again @reader"); err != nil {
			t.Fatal(err)
		}
	}
	key := apiKeyFor(t, f, f.reader)
	first := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread", key))
	if len(first.Replies) != 1 || len(first.Mentions) != pageSize || first.NextPage == nil {
		t.Fatalf("first page: %d replies, %d mentions, next %v", len(first.Replies), len(first.Mentions), first.NextPage)
	}
	second := decodeUnread(t, apiGet(t, f.app, "/api/v1/unread?page=2", key))
	if len(second.Replies) != 0 || len(second.Mentions) != 1 || second.NextPage != nil {
		t.Fatalf("second page: %+v", second)
	}
}

// No random string authenticates.
func TestAPIRandomKeysNeverAuthenticate(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	apiKeyFor(t, f, f.reader)
	rng := rand.New(rand.NewPCG(1, 2))
	alphabet := "0123456789abcdefghijklmnopqrstuvwxyz_-.~+/="
	for range 300 {
		n := rng.IntN(60)
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.IntN(len(alphabet))]
		}
		candidate := string(b)
		if rng.IntN(2) == 0 {
			candidate = token.NewPrefixed(apiKeyScheme).Full
		}
		if w := apiGet(t, f.app, "/api/v1/unread", candidate); w.Code != http.StatusUnauthorized {
			t.Fatalf("%q authenticated: %d", candidate, w.Code)
		}
	}
}

func TestAPIKeysAreManagedFromTheAccount(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	page := reader.request("GET", "/account", nil, nil).Body.String()
	if !strings.Contains(page, `id="account-api-keys"`) || !strings.Contains(page, "You have no API keys.") || !strings.Contains(page, "Read: See your unread replies") {
		t.Fatalf("account keys section:\n%s", page)
	}
	// Creating a key asks for the current password.
	for _, wrong := range []url.Values{{"name": {"No password"}}, {"name": {"Bad password"}, "current_password": {"not it"}}} {
		if w := reader.post("/account/keys", wrong); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Enter your current password") {
			t.Fatalf("a key without the password: %d", w.Code)
		}
	}
	if n, _ := f.app.store.apiKeys(t.Context(), f.reader.ID); len(n) != 0 {
		t.Fatal("a key was created without the password")
	}
	w := reader.post("/account/keys", url.Values{"name": {"Kitchen <dashboard>"}, "current_password": {"a long test password"}})
	requireStatus(t, w, http.StatusOK)
	match := regexp.MustCompile(`value="(wit_[0-9a-z]{12}_[0-9a-z]{32})"`).FindStringSubmatch(w.Body.String())
	if match == nil || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "Kitchen &lt;dashboard&gt;") {
		t.Fatalf("new key page:\n%s", w.Body.String())
	}
	key := match[1]
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusOK)
	// The key is shown once and only its digest is stored.
	again := reader.request("GET", "/account", nil, nil).Body.String()
	if strings.Contains(again, key) {
		t.Fatal("the full key was shown again")
	}
	var stored string
	if err := f.app.store.db.QueryRow("SELECT key_hash||prefix||scopes FROM api_keys").Scan(&stored); err != nil || strings.Contains(stored, key) || !strings.HasSuffix(stored, "read") {
		t.Fatalf("stored key: %q %v", stored, err)
	}
	if !strings.Contains(reader.request("GET", "/account", nil, nil).Body.String(), "last used") {
		t.Fatal("using the key did not record it")
	}
	// Names are checked.
	for _, bad := range []url.Values{{"name": {""}}, {"name": {strings.Repeat("n", 61)}}, {"name": {"tab\there"}}, {"name": {"a", "b"}}} {
		bad.Set("current_password", "a long test password")
		if w := reader.post("/account/keys", bad); w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusBadRequest {
			t.Errorf("name %q: %d", bad, w.Code)
		}
	}
	// Someone else cannot revoke it; its owner can.
	var id int64
	if err := f.app.store.db.QueryRow("SELECT id FROM api_keys").Scan(&id); err != nil {
		t.Fatal(err)
	}
	outsider := sessionClient(t, f.app, f.outsider)
	outsider.request("GET", "/", nil, nil)
	requireStatus(t, outsider.post(fmt.Sprintf("/account/keys/%d/revoke", id), nil), http.StatusNotFound)
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusOK)
	w = reader.post(fmt.Sprintf("/account/keys/%d/revoke", id), nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account?saved=key-revoked#account-api-keys" {
		t.Fatalf("revoke: %d %s", w.Code, w.Header().Get("Location"))
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
	requireStatus(t, reader.post(fmt.Sprintf("/account/keys/%d/revoke", id), nil), http.StatusNotFound)
	// Each member holds at most apiKeyLimit keys.
	for range apiKeyLimit {
		apiKeyFor(t, f, f.reader)
	}
	if w := reader.post("/account/keys", url.Values{"name": {"One too many"}, "current_password": {"a long test password"}}); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "20 API keys") {
		t.Fatalf("past the limit: %d", w.Code)
	}
}

func TestAPIKeyRoutesExist(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := sessionClient(t, f.app, f.reader)
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/", nil, nil)
	for _, path := range []string{"/account/keys", "/account/keys/1/revoke"} {
		if w := reader.request("GET", path, nil, nil); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", path, w.Code)
		}
		if w := guest.post(path, url.Values{"name": {"x"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
			t.Errorf("guest POST %s: %d %s", path, w.Code, w.Header().Get("Location"))
		}
	}
	// Creating a key needs the form token.
	if w := reader.request("POST", "/account/keys", url.Values{"name": {"Forged"}}, nil); w.Code != http.StatusForbidden {
		t.Fatalf("a key was created without the form token: %d", w.Code)
	}
	for _, bad := range []string{"0", "-1", "abc"} {
		if w := reader.post("/account/keys/"+bad+"/revoke", nil); w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Errorf("revoke %q: %d", bad, w.Code)
		}
	}
}

func TestAPIKeyLastUseIsThrottled(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	key := apiKeyFor(t, f, f.reader)
	s, ctx := f.app.store, t.Context()
	now := time.Now()
	read := func() int64 {
		t.Helper()
		var at int64
		if err := s.db.QueryRow("SELECT coalesce(last_used_at,0) FROM api_keys").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if _, _, _, err := s.apiKeyUser(ctx, key, now); err != nil || read() != now.Unix() {
		t.Fatalf("first use: %v %d", err, read())
	}
	if _, _, _, err := s.apiKeyUser(ctx, key, now.Add(30*time.Second)); err != nil || read() != now.Unix() {
		t.Fatal("a use within the minute was written")
	}
	if _, _, _, err := s.apiKeyUser(ctx, key, now.Add(apiKeyTouch)); err != nil || read() != now.Add(apiKeyTouch).Unix() {
		t.Fatal("a use after the minute was not written")
	}
	// A stored scope this release does not know grants nothing.
	if _, err := s.db.Exec("UPDATE api_keys SET scopes='read write'"); err != nil {
		t.Fatal(err)
	}
	if _, grant, _, err := s.apiKeyUser(ctx, key, now); err != nil || grant.Has("read") || !grant.Valid() {
		t.Fatalf("unknown stored scope: %v %v", grant.Names(), err)
	}
	if w := apiGet(t, f.app, "/api/v1/unread", key); w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("a key with an unreadable scope list: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
}

func TestAPIKeySchema(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	hash := strings.Repeat("a", 64)
	for _, c := range []struct {
		name string
		sql  string
		args []any
	}{
		{"no name", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'',?,?,'read',1)", []any{f.reader.ID, "aaaaaaaaaaaa", hash}},
		{"long name", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,?,?,?,'read',1)", []any{f.reader.ID, strings.Repeat("n", 61), "aaaaaaaaaaaa", hash}},
		{"short prefix", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'k','abc',?,'read',1)", []any{f.reader.ID, hash}},
		{"short hash", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'k','aaaaaaaaaaaa','abc','read',1)", []any{f.reader.ID}},
		{"no scopes", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'k','aaaaaaaaaaaa',?,'',1)", []any{f.reader.ID, hash}},
		{"no time", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'k','aaaaaaaaaaaa',?,'read',0)", []any{f.reader.ID, hash}},
		{"unknown member", "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(99999,'k','aaaaaaaaaaaa',?,'read',1)", []any{hash}},
	} {
		if _, err := s.db.Exec(c.sql, c.args...); err == nil {
			t.Errorf("%s was accepted", c.name)
		}
	}
	insert := "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,'k','bbbbbbbbbbbb',?,'read',1)"
	if _, err := s.db.Exec(insert, f.reader.ID, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(insert, f.writer.ID, hash); err == nil {
		t.Error("two keys shared a prefix")
	}
	if _, err := s.db.Exec("UPDATE api_keys SET terms=0"); err == nil {
		t.Error("terms 0 was accepted")
	}
	if !slices.Equal(apiScopes.All().Names(), []string{"read"}) {
		t.Fatalf("declared scopes: %v", apiScopes.All().Names())
	}
}

// Guessing the password through the key form is paced like signing in.
func TestAPIKeyPasswordGuessesArePaced(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	limited := false
	for range 30 {
		w := reader.post("/account/keys", url.Values{"name": {"Guess"}, "current_password": {"wrong guess"}})
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
		requireStatus(t, w, http.StatusForbidden)
	}
	if !limited {
		t.Fatal("thirty wrong passwords were all checked")
	}
	if w := reader.post("/account/keys", url.Values{"name": {"Right"}, "current_password": {"a long test password"}}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("the right password got through the limit: %d", w.Code)
	}
}
