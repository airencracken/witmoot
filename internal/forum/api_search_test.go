// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/token"
)

func decodeAPISearch(t *testing.T, w *httptest.ResponseRecorder) apiSearchResponse {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
	var out apiSearchResponse
	decoder := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil || out.Items == nil {
		t.Fatal(err, w.Body)
	}
	return out
}

func TestAPISearchContract(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	key := apiKeyFor(t, f, f.reader)
	ask := func(query string) *httptest.ResponseRecorder {
		return apiGet(t, f.app, "/api/v1/search?"+query, key)
	}
	if w := ask("q=lake"); w.Body.String() != "{\"items\":[],\"more\":false}\n" {
		t.Fatal("empty", w.Code, w.Body)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "SECRETWORD at the lake"); err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "<b>Lake</b> days", "Bring towels", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	for id, at := range map[int64]int64{f.topicID: 1000, second: 2000} {
		if _, err := s.db.Exec("UPDATE topics SET updated_at=? WHERE id=?", at, id); err != nil {
			t.Fatal(err)
		}
	}
	w := ask("q=+Lake+")
	page := decodeAPISearch(t, w)
	want := []apiSearchItem{
		{Kind: "conversation", ID: second, Page: second, From: "writer", About: "<b>Lake</b> days", Group: "Hidden planning room", At: time.Unix(2000, 0).UTC()},
		{Kind: "conversation", ID: f.topicID, Page: f.topicID, From: "writer", About: "Secret party plans", Group: "Hidden planning room", At: time.Unix(1000, 0).UTC()},
	}
	if len(page.Items) != 2 || page.More || page.Items[0] != want[0] || page.Items[1] != want[1] {
		t.Fatalf("%+v", page)
	}
	// Witmoot's API never says what posts say, only that one matched.
	if strings.Contains(w.Body.String(), "SECRETWORD") || strings.Contains(w.Body.String(), "towels") || strings.Contains(w.Body.String(), "<b>") {
		t.Fatal("a result carries post text or raw markup", w.Body)
	}
	if page = decodeAPISearch(t, ask("limit=1&q=lake")); len(page.Items) != 1 || !page.More || page.Items[0].ID != second {
		t.Fatalf("limit %+v", page)
	}
	if page = decodeAPISearch(t, ask("limit=2&q=lake")); len(page.Items) != 2 || page.More {
		t.Fatalf("exact limit %+v", page)
	}
	for _, query := range []string{"", "q=", "q=+", "q=a&q=b", "q=a&limit=0", "q=a&limit=21", "q=a&limit=02", "q=a&limit=1&limit=1", "q=%zz", "limit=2",
		"q=a&page=2", "q=a&user=1", "q=a%00b", "q=%ff", "q=" + strings.Repeat("x", searchLength+1)} {
		if w := ask(query); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error":"invalid_request"`) {
			t.Errorf("%q: %d %s", query, w.Code, w.Body)
		}
	}
	for _, query := range []string{"%", "_", "' OR 1=1 --", `\`, "*"} {
		if page := decodeAPISearch(t, ask("q="+url.QueryEscape(query))); len(page.Items) != 0 {
			t.Errorf("%q is not literal: %+v", query, page)
		}
	}
	if w := apiGet(t, f.app, "/api/v1/search?q=lake", ""); w.Code != http.StatusUnauthorized {
		t.Fatal("no key", w.Code)
	}
}

// Each member's key finds exactly what their own search page finds, as their
// access is now.
func TestAPISearchFollowsCurrentAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	keys := map[*User]string{f.owner: apiKeyFor(t, f, f.owner), f.writer: apiKeyFor(t, f, f.writer), f.reader: apiKeyFor(t, f, f.reader), f.outsider: apiKeyFor(t, f, f.outsider)}
	check := func(when string, want map[*User]int) {
		t.Helper()
		for user, key := range keys {
			for _, query := range []string{"party", "original"} {
				page := decodeAPISearch(t, apiGet(t, f.app, "/api/v1/search?q="+query, key))
				own := sessionClient(t, f.app, user).request("GET", "/search?q="+query, nil, nil).Body.String()
				if len(page.Items) != want[user] || strings.Contains(own, fmt.Sprintf("/topics/%d", f.topicID)) != (want[user] > 0) {
					t.Errorf("%s: member %d finds %+v for %q", when, user.ID, page, query)
				}
			}
		}
	}
	check("private board", map[*User]int{f.owner: 1, f.writer: 1, f.reader: 1})
	if _, err := s.db.Exec("DELETE FROM board_members WHERE user_id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	check("after losing access", map[*User]int{f.owner: 1, f.writer: 1})
	if _, err := s.db.Exec("UPDATE posts SET removed=1,body='This message was removed by a site owner.' WHERE id=?", f.postID); err != nil {
		t.Fatal(err)
	}
	if page := decodeAPISearch(t, apiGet(t, f.app, "/api/v1/search?q=original", keys[f.writer])); len(page.Items) != 0 {
		t.Errorf("a removed post was found: %+v", page)
	}
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	var refusal apiError
	if w := apiGet(t, f.app, "/api/v1/search?q=party", keys[f.writer]); w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error != "forbidden" {
		t.Fatalf("personal mode: %d %s", w.Code, w.Body)
	}
	if page := decodeAPISearch(t, apiGet(t, f.app, "/api/v1/search?q=party", keys[f.owner])); len(page.Items) != 1 {
		t.Errorf("the owner of a personal forum finds %+v", page)
	}
}

// A key made before the upgrade was approved for less, and stays at that.
func TestAPISearchDoesNotWidenOlderKeys(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	old := openSchemaStore(t, path, 35)
	key := token.NewPrefixed(apiKeyScheme)
	if _, err := old.Exec(`INSERT INTO users(id,username,password_hash,role,created_at) VALUES(1,'olive','h','owner',1);
		INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(1,'Older',?,?,'read',1)`, key.Prefix, key.Hash); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogged("store", s)
	keys, err := s.apiKeys(t.Context(), 1)
	if _, _, terms, keyErr := s.apiKeyUser(t.Context(), key.Full, time.Now()); err != nil || keyErr != nil || terms != 1 || len(keys) != 1 || !keys[0].UnreadOnly {
		t.Fatalf("an upgraded key has terms %d: %+v, %v, %v", terms, keys, err, keyErr)
	}

	f := privateBoardFixture(t)
	older := apiKeyFor(t, f, f.reader)
	if _, err := f.app.store.db.Exec("UPDATE api_keys SET terms=1"); err != nil {
		t.Fatal(err)
	}
	w := apiGet(t, f.app, "/api/v1/search?q=party", older)
	var refusal apiError
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || w.Code != http.StatusForbidden || refusal.Error != "approval_needed" || refusal.Message == "" || strings.Contains(w.Body.String(), "party") {
		t.Fatal("an older key", w.Code, w.Body, err)
	}
	if w := apiGet(t, f.app, "/api/v1/unread", older); w.Code != http.StatusOK {
		t.Fatal("an older key lost unread replies", w.Code)
	}
	reader := sessionClient(t, f.app, f.reader)
	if page := reader.request("GET", "/account", nil, nil).Body.String(); !strings.Contains(page, "Read (unread only)") {
		t.Fatal("the key list overstates an older key")
	}
	newer := apiKeyFor(t, f, f.reader)
	if page := decodeAPISearch(t, apiGet(t, f.app, "/api/v1/search?q=party", newer)); len(page.Items) != 1 {
		t.Fatalf("after approving again: %+v", page)
	}
	if page := reader.request("GET", "/account", nil, nil).Body.String(); strings.Count(page, "(unread only)") != 1 {
		t.Fatal("the key list understates a new key")
	}
	read, _ := apiScopes.Lookup("read")
	for _, words := range []string{"unread replies and mentions", "search the conversations you can read", "looks through what posts say but never shows it"} {
		if !strings.Contains(read.Description, words) {
			t.Errorf("the approval does not mention %q", words)
		}
	}
}

// No log line has the words of a search, even when the search fails.
func TestAPISearchLeavesNoTrace(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f := privateBoardFixture(t)
	key := apiKeyFor(t, f, f.reader)
	reader := sessionClient(t, f.app, f.reader)
	ask := func() {
		for _, query := range []string{"q=zanzibar", "q=zanzibar&limit=99", "q=zanzibar%00", "q=zanzibar&q=zanzibar"} {
			apiGet(t, f.app, "/api/v1/search?"+query, key)
			reader.request("GET", "/search?"+query, nil, nil)
		}
	}
	ask()
	if _, err := f.app.store.db.Exec("ALTER TABLE posts RENAME COLUMN body TO gone"); err != nil {
		t.Fatal(err)
	}
	log.Reset()
	if w := apiGet(t, f.app, "/api/v1/search?q=zanzibar", key); w.Code != http.StatusInternalServerError || log.Len() == 0 {
		t.Fatal("broken database", w.Code, log.String())
	}
	ask()
	if strings.Contains(strings.ToLower(log.String()), "zanzibar") {
		t.Error("the log has the search:", log.String())
	}
}
