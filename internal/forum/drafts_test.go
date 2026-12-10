// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func draftCount(t *testing.T, f accessFixture, where string, args ...any) int {
	t.Helper()
	var n int
	if err := f.app.store.db.QueryRow("SELECT count(*) FROM drafts WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// autosave sends what htmx sends while the member types.
func autosave(c *testClient, path string, form url.Values) *http.Response {
	if cookie := c.cookies[c.app.cookieName("csrf")]; cookie != nil {
		form.Set("csrf", cookie.Value)
	}
	return c.request("POST", path, form, map[string]string{"HX-Request": "true"}).Result()
}

func TestReplyDraftsAutosaveAndComeBack(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	topic := fmt.Sprintf("/topics/%d", f.topicID)
	page := writer.request("GET", topic, nil, nil)
	if !strings.Contains(page.Body.String(), `hx-post="/topics/`+fmt.Sprint(f.topicID)+`/draft"`) || !strings.Contains(page.Body.String(), "Save draft") {
		t.Fatal("the reply form neither autosaves nor offers Save draft")
	}
	response := autosave(writer, topic+"/draft", url.Values{"body": {"Half a thought <b>bold</b>"}})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("autosave: %d", response.StatusCode)
	}
	if n := draftCount(t, f, "user_id=? AND topic_id=?", f.writer.ID, f.topicID); n != 1 {
		t.Fatalf("%d drafts after autosave", n)
	}
	// A second save replaces the first instead of adding one.
	autosave(writer, topic+"/draft", url.Values{"body": {"A whole thought <b>bold</b>"}})
	w := writer.request("GET", topic, nil, nil)
	body := w.Body.String()
	if !strings.Contains(body, "A whole thought &lt;b&gt;bold&lt;/b&gt;</textarea>") || !strings.Contains(body, "Draft from") || !strings.Contains(body, "Discard draft") {
		t.Fatalf("the topic page does not restore the draft:\n%s", body)
	}
	if n := draftCount(t, f, "user_id=?", f.writer.ID); n != 1 {
		t.Fatalf("%d drafts after two saves", n)
	}
	// Recent and the board list say there is a draft, to its author only.
	for _, path := range []string{"/recent", fmt.Sprintf("/boards/%d", f.boardID)} {
		if !strings.Contains(writer.request("GET", path, nil, nil).Body.String(), "You have a draft here") {
			t.Errorf("%s does not mention the draft", path)
		}
		if strings.Contains(sessionClient(t, f.app, f.reader).request("GET", path, nil, nil).Body.String(), "You have a draft here") {
			t.Errorf("%s shows another member's draft", path)
		}
	}
	reader := sessionClient(t, f.app, f.reader)
	if strings.Contains(reader.request("GET", topic, nil, nil).Body.String(), "A whole thought") {
		t.Fatal("another member saw the draft")
	}
	// Posting removes it.
	requireStatus(t, writer.post(topic+"/replies", url.Values{"body": {"A whole thought <b>bold</b>"}}), http.StatusSeeOther)
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatalf("posting left %d drafts", n)
	}
	if strings.Contains(writer.request("GET", "/recent", nil, nil).Body.String(), "You have a draft here") {
		t.Fatal("Recent still shows a posted draft")
	}
	// An autosave that set off before the post arrived does not bring it back.
	autosave(writer, topic+"/draft", url.Values{"body": {"A whole thought <b>bold</b>"}})
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("a late autosave brought back the posted draft")
	}
}

func TestDraftsWorkWithoutJavaScript(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	writer.request("GET", "/", nil, nil)
	board := fmt.Sprintf("/boards/%d", f.boardID)
	// Save draft is a plain form button.
	w := writer.post(board+"/draft", url.Values{"title": {"Picnic"}, "body": {"Bring blankets"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != board+"/new?draft=saved#body" {
		t.Fatalf("Save draft: %d %s", w.Code, w.Header().Get("Location"))
	}
	page := writer.request("GET", board+"/new?draft=saved", nil, nil).Body.String()
	if !strings.Contains(page, `value="Picnic"`) || !strings.Contains(page, "Bring blankets</textarea>") || !strings.Contains(page, "Draft saved. Only you can see it") {
		t.Fatalf("the compose form does not restore the draft:\n%s", page)
	}
	if !strings.Contains(writer.request("GET", board, nil, nil).Body.String(), "You have a draft here: Picnic") {
		t.Fatal("the board does not mention the new-conversation draft")
	}
	// A post that fails keeps what was typed even when nothing autosaved.
	requireStatus(t, writer.post(board+"/draft/discard", nil), http.StatusSeeOther)
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("Discard draft kept it")
	}
	w = writer.post(board+"/new", url.Values{"title": {"Pi"}, "body": {"Too short a title"}, "audience": {"members"}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "Your text is saved as a draft.") {
		t.Fatalf("failed post: %d\n%s", w.Code, w.Body.String())
	}
	if n := draftCount(t, f, "user_id=? AND board_id=? AND title='Pi' AND body='Too short a title'", f.writer.ID, f.boardID); n != 1 {
		t.Fatal("a failed post was not kept as a draft")
	}
	long := strings.Repeat("x", postBodyLimit+1)
	w = writer.post(fmt.Sprintf("/topics/%d/replies", f.topicID), url.Values{"body": {long}})
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "saved as a draft") {
		t.Fatalf("an oversized reply claimed to be saved: %d", w.Code)
	}
	// Starting the conversation removes the board draft.
	w = writer.post(board+"/new", url.Values{"title": {"Picnic plans"}, "body": {"Too short a title"}, "audience": {"members"}})
	requireStatus(t, w, http.StatusSeeOther)
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("starting the conversation left its draft")
	}
}

func TestDraftsArePrivateAndLimited(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	outsider := sessionClient(t, f.app, f.outsider)
	reader := sessionClient(t, f.app, f.reader)
	outsider.request("GET", "/", nil, nil)
	reader.request("GET", "/", nil, nil)
	// Neither a member who cannot see the conversation nor one who may only
	// read it can keep a draft there, and both get the usual answers.
	requireStatus(t, outsider.post(fmt.Sprintf("/topics/%d/draft", f.topicID), url.Values{"body": {"Sneaky"}}), http.StatusNotFound)
	requireStatus(t, reader.post(fmt.Sprintf("/topics/%d/draft", f.topicID), url.Values{"body": {"Read only"}}), http.StatusNotFound)
	requireStatus(t, outsider.post(fmt.Sprintf("/boards/%d/draft", f.boardID), url.Values{"body": {"Sneaky"}}), http.StatusNotFound)
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatalf("%d drafts saved without access", n)
	}
	// Sizes follow the post limits, and a reply has no title.
	writer := sessionClient(t, f.app, f.writer)
	writer.request("GET", "/", nil, nil)
	for _, form := range []url.Values{
		{"body": {strings.Repeat("y", postBodyLimit+1)}},
		{"body": {"ok"}, "title": {"A reply has no title"}},
		{"body": {"bad\x00byte"}},
		{"body": {"once", "twice"}},
	} {
		response := autosave(writer, fmt.Sprintf("/topics/%d/draft", f.topicID), form)
		if response.StatusCode != http.StatusUnprocessableEntity && response.StatusCode != http.StatusBadRequest {
			t.Errorf("draft %q: %d", form, response.StatusCode)
		}
	}
	if err := s.saveDraft(ctx, *f.writer, draftTarget{board: f.boardID}, strings.Repeat("t", topicTitleLimit+1), "body"); err != errDraftSize {
		t.Fatalf("an overlong title: %v", err)
	}
	// Each member keeps at most draftLimit drafts.
	for i := range draftLimit {
		if _, err := s.db.Exec("INSERT INTO topics(board_id,author_id,title,audience,created_at,updated_at) VALUES(?,?,?,'members',1,1)", f.boardID, f.writer.ID, fmt.Sprint("Filler ", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("INSERT INTO drafts(user_id,topic_id,body,updated_at) VALUES(?,last_insert_rowid(),'x',?)", f.writer.ID, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.saveDraft(ctx, *f.writer, draftTarget{topic: f.topicID}, "", "One more"); err != errDraftLimit {
		t.Fatalf("draft past the limit: %v", err)
	}
	response := autosave(writer, fmt.Sprintf("/topics/%d/draft", f.topicID), url.Values{"body": {"One more"}})
	if response.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("autosave past the limit: %d", response.StatusCode)
	}
	// Replacing an existing draft is still allowed at the limit.
	var filler int64
	if err := s.db.QueryRow("SELECT topic_id FROM drafts WHERE user_id=? LIMIT 1", f.writer.ID).Scan(&filler); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDraft(ctx, *f.writer, draftTarget{topic: filler}, "", "Rewritten"); err != nil {
		t.Fatalf("rewriting a draft at the limit: %v", err)
	}
}

func TestDraftsExpireAndFollowAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	save := func(user *User, target draftTarget, body string) {
		t.Helper()
		if err := s.saveDraft(ctx, *user, target, "", body); err != nil {
			t.Fatal(err)
		}
	}
	save(f.writer, draftTarget{topic: f.topicID}, "Old words")
	old := time.Now().Add(-draftLifetime - time.Minute).Unix()
	if _, err := s.db.Exec("UPDATE drafts SET updated_at=?", old); err != nil {
		t.Fatal(err)
	}
	if d, err := s.loadDraft(ctx, f.writer, draftTarget{topic: f.topicID}); err != nil || d.UpdatedAt != 0 {
		t.Fatalf("an expired draft came back: %+v %v", d, err)
	}
	if err := s.SweepDrafts(ctx); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("the sweep kept an expired draft")
	}
	// Losing write access removes the draft; so does losing the board.
	save(f.writer, draftTarget{topic: f.topicID}, "Kept while I can write")
	save(f.writer, draftTarget{board: f.boardID}, "A new one")
	if _, err := s.db.Exec("UPDATE board_members SET access='read' WHERE user_id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SweepDrafts(ctx); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatalf("%d drafts outlived write access", n)
	}
	if _, err := s.db.Exec("UPDATE board_members SET access='write' WHERE user_id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	// Looking at a page drops a draft whose access went, before the sweep.
	save(f.writer, draftTarget{topic: f.topicID}, "Shown only while allowed")
	if _, err := s.db.Exec("DELETE FROM board_members WHERE user_id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if found, err := s.draftTopics(ctx, f.writer, []int64{f.topicID}); err != nil || found[f.topicID] {
		t.Fatalf("a draft without access was marked: %v %v", found, err)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("a draft without access was kept after it was looked at")
	}
	// So does the forum turning personal, where members cannot post.
	if _, err := s.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'write')", f.boardID, f.writer.ID); err != nil {
		t.Fatal(err)
	}
	save(f.writer, draftTarget{topic: f.topicID}, "Before the forum closed")
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	if err := s.SweepDrafts(ctx); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("a member's draft outlived a personal forum")
	}
	if err := s.SetMode(ctx, ModeOpen); err != nil {
		t.Fatal(err)
	}
	// Suspension and account deletion remove drafts.
	other := &User{ID: testMember(t, s, "sam"), Role: "member"}
	save(other, draftTarget{board: 1}, "Suspend me")
	var revision int64
	if err := s.db.QueryRow("SELECT suspension_revision FROM users WHERE id=?", other.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeMember(ctx, f.owner.ID, other.ID, revision, "suspend", "sam"); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "user_id=?", other.ID); n != 0 {
		t.Fatal("suspension kept the member's drafts")
	}
	third := &User{ID: testMember(t, s, "kit"), Role: "member"}
	save(third, draftTarget{board: 1}, "Delete me")
	if _, err := s.db.Exec("UPDATE users SET deleted=1, suspended=1, password_hash='', email='', can_invite=0 WHERE id=?", third.ID); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "user_id=?", third.ID); n != 0 {
		t.Fatal("deleting the account kept its drafts")
	}
}

func TestDraftsAreInTheAccountExport(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if err := s.saveDraft(ctx, *f.writer, draftTarget{topic: f.topicID}, "", "Unsent reply"); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDraft(ctx, *f.writer, draftTarget{board: f.boardID}, "Unsent title", "Unsent start"); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDraft(ctx, *f.reader, draftTarget{board: 1}, "", "Not the writer's"); err != nil {
		t.Fatal(err)
	}
	entries, _, _ := readExport(t, sessionClient(t, f.app, f.writer))
	manifest := decodeManifest(t, entries)
	if len(manifest.Drafts) != 2 {
		t.Fatalf("export drafts: %+v", manifest.Drafts)
	}
	found := map[string]exportDraft{}
	for _, d := range manifest.Drafts {
		found[d.Body] = d
	}
	if d := found["Unsent reply"]; d.TopicID != f.topicID || d.Where != "Secret party plans" || d.Title != "" || d.UpdatedAt == "" {
		t.Fatalf("reply draft: %+v", d)
	}
	if d := found["Unsent start"]; d.BoardID != f.boardID || d.Where != "Hidden planning room" || d.Title != "Unsent title" {
		t.Fatalf("conversation draft: %+v", d)
	}
	archive := string(entries["archive.html"])
	if !strings.Contains(archive, "Your drafts") || !strings.Contains(archive, "Reply in Secret party plans") || strings.Contains(archive, "Not the writer") {
		t.Fatalf("archive drafts:\n%s", archive)
	}
}

func TestDraftRoutesExist(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/", nil, nil)
	writer.request("GET", "/", nil, nil)
	for _, path := range []string{
		fmt.Sprintf("/topics/%d/draft", f.topicID), fmt.Sprintf("/topics/%d/draft/discard", f.topicID),
		fmt.Sprintf("/boards/%d/draft", f.boardID), fmt.Sprintf("/boards/%d/draft/discard", f.boardID),
	} {
		if w := writer.request("GET", path, nil, nil); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", path, w.Code)
		}
		if w := guest.post(path, url.Values{"body": {"x"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
			t.Errorf("guest POST %s: %d %s", path, w.Code, w.Header().Get("Location"))
		}
	}
	// A signed-out autosave answers in place instead of redirecting.
	response := autosave(guest, fmt.Sprintf("/topics/%d/draft", f.topicID), url.Values{"body": {"x"}})
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed-out autosave: %d", response.StatusCode)
	}
	for _, bad := range []string{"0", "-1", "abc", "99999"} {
		if w := writer.post("/topics/"+bad+"/draft", url.Values{"body": {"x"}}); w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Errorf("draft for topic %q: %d", bad, w.Code)
		}
	}
}

func TestDraftsNeedTheFormToken(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	writer.request("GET", "/", nil, nil)
	path := fmt.Sprintf("/topics/%d/draft", f.topicID)
	for _, token := range []string{"", strings.Repeat("0", 64)} {
		w := writer.request("POST", path, url.Values{"body": {"Forged"}, "csrf": {token}}, map[string]string{"HX-Request": "true"})
		if w.Code != http.StatusForbidden {
			t.Errorf("token %q: %d", token, w.Code)
		}
	}
	w := writer.request("POST", fmt.Sprintf("/topics/%d/draft/discard", f.topicID), url.Values{}, nil)
	if w.Code != http.StatusForbidden {
		t.Errorf("discard without a token: %d", w.Code)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("a forged request saved a draft")
	}
}

// A post and the removal of its draft happen together.
func TestDraftRemovalIsPartOfThePost(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if err := s.saveDraft(ctx, *f.writer, draftTarget{topic: f.topicID}, "", "Keep me"); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDraft(ctx, *f.writer, draftTarget{board: f.boardID}, "", "Keep me too"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_drafts BEFORE DELETE ON drafts BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := s.db.QueryRow("SELECT count(*) FROM posts").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Keep me"); err == nil {
		t.Fatal("the reply succeeded although its draft stayed")
	}
	if _, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "A title", "Keep me too", AudienceMembers); err == nil {
		t.Fatal("the conversation started although its draft stayed")
	}
	var after int
	if err := s.db.QueryRow("SELECT count(*) FROM posts").Scan(&after); err != nil || after != before {
		t.Fatalf("posts went from %d to %d: %v", before, after, err)
	}
	if n := draftCount(t, f, "1"); n != 2 {
		t.Fatalf("%d drafts left", n)
	}
}

func TestDraftSchema(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	now := time.Now().Unix()
	for _, c := range []struct {
		name string
		sql  string
		args []any
	}{
		{"neither target", "INSERT INTO drafts(user_id,body,updated_at) VALUES(?,'x',?)", []any{f.writer.ID, now}},
		{"both targets", "INSERT INTO drafts(user_id,topic_id,board_id,body,updated_at) VALUES(?,?,?,'x',?)", []any{f.writer.ID, f.topicID, f.boardID, now}},
		{"a reply with a title", "INSERT INTO drafts(user_id,topic_id,title,body,updated_at) VALUES(?,?,'t','x',?)", []any{f.writer.ID, f.topicID, now}},
		{"empty", "INSERT INTO drafts(user_id,board_id,updated_at) VALUES(?,?,?)", []any{f.writer.ID, f.boardID, now}},
		{"no time", "INSERT INTO drafts(user_id,board_id,body,updated_at) VALUES(?,?,'x',0)", []any{f.writer.ID, f.boardID}},
		{"too long", "INSERT INTO drafts(user_id,board_id,body,updated_at) VALUES(?,?,?,?)", []any{f.writer.ID, f.boardID, strings.Repeat("x", postBodyLimit+1), now}},
		{"title too long", "INSERT INTO drafts(user_id,board_id,title,body,updated_at) VALUES(?,?,?,'x',?)", []any{f.writer.ID, f.boardID, strings.Repeat("x", topicTitleLimit+1), now}},
		{"unknown member", "INSERT INTO drafts(user_id,board_id,body,updated_at) VALUES(99999,?,'x',?)", []any{f.boardID, now}},
	} {
		if _, err := s.db.Exec(c.sql, c.args...); err == nil {
			t.Errorf("%s was accepted", c.name)
		}
	}
	insert := "INSERT INTO drafts(user_id,topic_id,body,updated_at) VALUES(?,?,'x',?)"
	if _, err := s.db.Exec(insert, f.writer.ID, f.topicID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(insert, f.writer.ID, f.topicID, now); err == nil {
		t.Error("a second reply draft for one conversation was accepted")
	}
	// Removing the conversation takes its drafts.
	if _, err := s.db.Exec("DELETE FROM attachments WHERE post_id IN (SELECT id FROM posts WHERE topic_id=?1); DELETE FROM posts WHERE topic_id=?1; DELETE FROM topics WHERE id=?1", f.topicID); err != nil {
		t.Fatal(err)
	}
	if n := draftCount(t, f, "1"); n != 0 {
		t.Fatal("a removed conversation kept its drafts")
	}
}

// Whatever order saves, discards and posts come in, a member has at most one
// draft per place, and it holds the last text saved.
func TestDraftsProperty(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	rng := rand.New(rand.NewPCG(7, 11))
	targets := []draftTarget{{topic: f.topicID}, {board: f.boardID}, {board: 1}}
	want := map[draftTarget]string{}
	for i := range 300 {
		target := targets[rng.IntN(len(targets))]
		switch rng.IntN(4) {
		case 0, 1:
			body := fmt.Sprintf("draft %d", i)
			if rng.IntN(5) == 0 {
				body = "  "
			}
			if err := s.saveDraft(ctx, *f.writer, target, "", body); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(body) == "" {
				delete(want, target)
			} else {
				want[target] = body
			}
		case 2:
			if err := s.discardDraft(ctx, f.writer.ID, target); err != nil {
				t.Fatal(err)
			}
			delete(want, target)
		case 3:
			if target.topic != 0 {
				if _, _, err := s.Reply(ctx, target.topic, f.writer.ID, fmt.Sprintf("posted %d", i)); err != nil {
					t.Fatal(err)
				}
				delete(want, target)
			}
		}
		for _, target := range targets {
			d, err := s.loadDraft(ctx, f.writer, target)
			if err != nil {
				t.Fatal(err)
			}
			if d.Body != want[target] {
				t.Fatalf("step %d: %+v holds %q, want %q", i, target, d.Body, want[target])
			}
		}
		if n := draftCount(t, f, "1"); n != len(want) {
			t.Fatalf("step %d: %d drafts stored, want %d", i, n, len(want))
		}
	}
}

// The server's background loop sweeps drafts as soon as it starts and stops
// with its context.
func TestBackgroundSweepsDrafts(t *testing.T) {
	f := privateBoardFixture(t)
	s := f.app.store
	if _, err := s.db.Exec("INSERT INTO drafts(user_id,topic_id,body,updated_at) VALUES(?,?,'stale',?)", f.writer.ID, f.topicID, time.Now().Add(-draftLifetime-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-emailConfirmKeep - time.Hour).Unix()
	if _, err := s.db.Exec("INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,'a@example.org',?,?)", strings.Repeat("c", 64), f.writer.ID, old, old+1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.app.RunBackground(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for draftCount(t, f, "1") != 0 || confirmationRows(t, f) != 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the background loop did not sweep the stale draft and confirmation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the background loop did not stop with its context")
	}
}

func confirmationRows(t *testing.T, f accessFixture) int {
	t.Helper()
	var n int
	if err := f.app.store.db.QueryRow("SELECT count(*) FROM email_confirmations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
