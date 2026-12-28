// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The week the tests ask about.
const (
	paperWeek  = "from=2026-12-20T08:00:00Z&until=2026-12-27T08:00:00Z"
	paperStart = int64(1797753600)
	paperEnd   = int64(1798358400)
)

func decodeAPIShared(t *testing.T, w *httptest.ResponseRecorder) apiSharedResponse {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
	var out apiSharedResponse
	decoder := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil || out.Items == nil {
		t.Fatal(err, w.Body)
	}
	return out
}

func TestAPISharedContract(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	key := apiKeyFor(t, f, f.reader)
	ask := func(query string) *httptest.ResponseRecorder {
		return apiGet(t, f.app, "/api/v1/shared?"+query, key)
	}
	at := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(query, err)
		}
	}
	at("UPDATE posts SET created_at=?", paperStart-1)
	at("UPDATE topics SET created_at=?", paperStart-1)
	if w := ask(paperWeek); w.Body.String() != "{\"items\":[],\"more\":false}\n" {
		t.Fatal("empty", w.Code, w.Body)
	}
	for _, user := range []*User{f.writer, f.owner, f.writer} {
		if _, _, err := s.Reply(ctx, f.topicID, user.ID, "SECRETWORD again"); err != nil {
			t.Fatal(err)
		}
	}
	at("UPDATE posts SET created_at=? WHERE body LIKE 'SECRET%'", paperStart)
	second, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "<b>Lake</b> days", "Bring towels", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	at("UPDATE posts SET created_at=? WHERE topic_id=?", paperEnd-1, second)
	at("UPDATE topics SET created_at=? WHERE id=?", paperEnd-1, second)
	w := ask(paperWeek)
	want := []apiSharedItem{
		{Kind: "conversation", ID: second, Page: second, From: "writer", About: "<b>Lake</b> days", Group: "Hidden planning room", People: []string{"writer"}, Started: true, At: time.Unix(paperEnd-1, 0).UTC()},
		{Kind: "conversation", ID: f.topicID, Page: f.topicID, From: "writer", About: "Secret party plans", Group: "Hidden planning room", People: []string{"host", "writer"}, At: time.Unix(paperStart, 0).UTC()},
	}
	if page := decodeAPIShared(t, w); page.More || !reflect.DeepEqual(page.Items, want) {
		t.Fatalf("%+v", page)
	}
	for _, words := range []string{"SECRETWORD", "towels", "<b>", "post_id", "unread"} {
		if strings.Contains(w.Body.String(), words) {
			t.Errorf("the list carries %q", words)
		}
	}
	if page := decodeAPIShared(t, ask(paperWeek+"&limit=1")); len(page.Items) != 1 || !page.More {
		t.Errorf("limit %+v", page)
	}
	if page := decodeAPIShared(t, ask(paperWeek+"&limit=2")); len(page.Items) != 2 || page.More {
		t.Errorf("exact limit %+v", page)
	}
	at("UPDATE posts SET created_at=? WHERE topic_id=?", paperEnd, second)
	at("UPDATE posts SET removed=1,body='This message was removed by a site owner.' WHERE topic_id=? AND created_at=?", f.topicID, paperStart)
	if page := decodeAPIShared(t, ask(paperWeek)); len(page.Items) != 0 {
		t.Errorf("next week's post and a removed one: %+v", page)
	}
	if w := ask("from=2026-12-20"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error":"invalid_request"`) {
		t.Error("a bad request", w.Code, w.Body)
	}
	if w := apiGet(t, f.app, "/api/v1/shared?"+paperWeek, ""); w.Code != http.StatusUnauthorized {
		t.Error("no key", w.Code)
	}
}

// Each member's key lists what they can read now, and reading the list leaves
// everything unread.
func TestAPISharedFollowsCurrentAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if _, err := s.db.Exec("UPDATE posts SET created_at=?", paperStart+5); err != nil {
		t.Fatal(err)
	}
	keys := map[*User]string{f.owner: apiKeyFor(t, f, f.owner), f.writer: apiKeyFor(t, f, f.writer), f.reader: apiKeyFor(t, f, f.reader), f.outsider: apiKeyFor(t, f, f.outsider)}
	unread := apiGet(t, f.app, "/api/v1/unread", keys[f.reader]).Body.String()
	check := func(when string, want map[*User]int) {
		t.Helper()
		for user, key := range keys {
			if page := decodeAPIShared(t, apiGet(t, f.app, "/api/v1/shared?"+paperWeek, key)); len(page.Items) != want[user] {
				t.Errorf("%s: member %d reads %+v", when, user.ID, page)
			}
		}
	}
	check("private board", map[*User]int{f.owner: 1, f.writer: 1, f.reader: 1})
	if got := apiGet(t, f.app, "/api/v1/unread", keys[f.reader]).Body.String(); got != unread {
		t.Error("reading the list changed what is unread:", got)
	}
	if _, err := s.db.Exec("DELETE FROM board_members WHERE user_id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	check("after losing access", map[*User]int{f.owner: 1, f.writer: 1})
	if _, err := s.db.Exec("UPDATE topics SET audience='owners'"); err != nil {
		t.Fatal(err)
	}
	check("a conversation among owners", map[*User]int{f.owner: 1})
	if _, err := s.db.Exec("UPDATE topics SET audience='members'; UPDATE boards SET archived=1"); err != nil {
		t.Fatal(err)
	}
	check("archived", map[*User]int{})
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	if w := apiGet(t, f.app, "/api/v1/shared?"+paperWeek, keys[f.writer]); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "approval_needed") {
		t.Error("personal mode", w.Code, w.Body)
	}
	if _, err := s.db.Exec("UPDATE api_keys SET terms=1"); err != nil {
		t.Fatal(err)
	}
	if w := apiGet(t, f.app, "/api/v1/shared?"+paperWeek, keys[f.owner]); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"error":"approval_needed"`) {
		t.Error("an older key", w.Code, w.Body)
	}
	if read, _ := apiScopes.Lookup("read"); !strings.Contains(read.Description, "list the ones people wrote in week by week") {
		t.Error("the approval does not mention the list:", read.Description)
	}
}

func TestAPISharedUsesTheRecentPostsIndex(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	rows, err := f.app.store.db.Query("EXPLAIN QUERY PLAN "+sharedQuery, append(readerArgs(f.reader), paperStart, paperEnd, 21)...)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRows(rows)
	plan := ""
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if rows.Err() != nil || !strings.Contains(plan, "posts_recent") {
		t.Error("the list reads every post:", plan, rows.Err())
	}
}

// The caller says when, exactly and within a week or so; anything else is
// refused rather than guessed at.
func TestSharedWindow(t *testing.T) {
	t.Parallel()
	const ends = "from=2026-12-20T08:00:00Z&until=2026-12-27T08:00:00Z"
	for query, limit := range map[string]int{ends: 20, ends + "&limit=1": 1, "limit=20&" + ends: 20,
		"from=2026-10-25T00:00:00%2B01:00&until=2026-11-01T00:00:00Z": 20, "from=2026-12-20T00:00:00Z&until=2026-12-28T00:00:00Z": 20} {
		if from, until, got, ok := sharedWindow(query); !ok || got != limit || !until.After(from) {
			t.Errorf("%s: %v %v %d %t", query, from, until, got, ok)
		}
	}
	for _, query := range []string{"", "from=2026-12-20T08:00:00Z", "until=2026-12-20T08:00:00Z", ends + "&from=2026-12-20T08:00:00Z", ends + "&until=2026-12-27T08:00:00Z",
		ends + "&limit=0", ends + "&limit=21", ends + "&limit=02", ends + "&limit=", ends + "&limit=1&limit=1", ends + "&user=2", ends + "&page=2", ends + "&%zz",
		"from=2026-12-20&until=2026-12-27", "from=1&until=2", "from=2026-12-27T08:00:00Z&until=2026-12-20T08:00:00Z", "from=2026-12-20T08:00:00Z&until=2026-12-20T08:00:00Z",
		"from=2026-12-20T00:00:00Z&until=2026-12-28T00:00:01Z", "from=1999-12-28T00:00:00Z&until=1999-12-31T00:00:00Z", "from=0001-01-01T00:00:00Z&until=9999-01-01T00:00:00Z"} {
		if _, _, _, ok := sharedWindow(query); ok {
			t.Errorf("%q was accepted", query)
		}
	}
}

func FuzzSharedWindow(f *testing.F) {
	f.Add("from=2026-12-20T08:00:00Z&until=2026-12-27T08:00:00Z&limit=3")
	f.Add("from=0000-01-01T00:00:00Z&until=9999-12-31T23:59:59-23:59")
	f.Fuzz(func(t *testing.T, query string) {
		from, until, limit, ok := sharedWindow(query)
		if ok && (!until.After(from) || until.Sub(from) > sharedSpan || limit < 1 || limit > sharedMax || from.Year() < 2000) {
			t.Fatal(query, from, until, limit)
		}
	})
}
