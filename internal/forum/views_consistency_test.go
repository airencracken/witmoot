//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/displaytime"
)

// consistencyFixture is one community seen through every view: the browser,
// the SSH reader, Recent, and the account and community archives.
type consistencyFixture struct {
	accessFixture
	suspended                    *User
	topic, extras, archivedTopic int64
	opening, reply, removed      int64
	created, edited              int64
}

func newConsistencyFixture(t *testing.T) consistencyFixture {
	t.Helper()
	f := consistencyFixture{accessFixture: privateBoardFixture(t)}
	s, ctx := f.app.store, t.Context()
	f.topic, f.opening = f.topicID, f.postID
	for user, zone := range map[*User]string{f.writer: "America/New_York", f.reader: "Asia/Tokyo", f.owner: "Europe/Berlin"} {
		if err := s.SetTimezone(ctx, user.ID, zone); err != nil {
			t.Fatal(err)
		}
		user.Timezone = zone
	}
	f.created, f.edited = time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC).Unix(), time.Date(2026, 3, 8, 7, 45, 0, 0, time.UTC).Unix()
	if _, err := s.db.Exec("UPDATE posts SET created_at=?, edited_at=?, revision=1 WHERE id=?", f.created, f.edited, f.opening); err != nil {
		t.Fatal(err)
	}
	f.suspended = &User{ID: testMember(t, s, "sam"), Role: "member"}
	if _, err := s.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'write')", f.boardID, f.suspended.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.reply, _, err = s.Reply(ctx, f.topic, f.suspended.ID, "Sam's reply before the break"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE users SET suspended=1 WHERE id=?", f.suspended.ID); err != nil {
		t.Fatal(err)
	}
	if f.removed, _, err = s.Reply(ctx, f.topic, f.writer.ID, "Something to take back"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemovePost(ctx, f.owner.ID, f.removed, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := s.saveThreadNote(ctx, f.writer.ID, f.topic, "Bring snacks; see Sam's post.", fmt.Sprint(f.reply), 0); err != nil {
		t.Fatal(err)
	}
	f.extras = extrasTopic(t, f.accessFixture, f.writer.ID)
	if err := s.votePoll(ctx, f.extras, f.writer.ID, []int{2}); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(ctx, f.extras, f.owner.ID, []int{2}); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(ctx, f.extras, f.writer.ID, "yes", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'write') ON CONFLICT DO UPDATE SET access='write'", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(ctx, f.extras, f.reader.ID, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(ctx, f.extras, f.reader.ID, "maybe", 0); err != nil {
		t.Fatal(err)
	}
	board, err := s.SaveBoard(ctx, f.owner.ID, Board{Name: "Last summer", Category: "Past", Description: "Put away"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.archivedTopic, err = s.CreateTopic(ctx, board, f.writer.ID, "The old allotment", "We grew beans", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	b, err := s.Board(ctx, board, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeBoard(ctx, f.owner.ID, board, b.Revision, "archive", ""); err != nil {
		t.Fatal(err)
	}
	return f
}

// view renders what one member sees; ok is false when the view refuses.
type view func(t *testing.T, f consistencyFixture, user *User, topic int64) (text string, ok bool)

func webView(t *testing.T, f consistencyFixture, user *User, topic int64) (string, bool) {
	w := sessionClient(t, f.app, user).request("GET", fmt.Sprintf("/topics/%d", topic), nil, nil)
	return html.UnescapeString(w.Body.String()), w.Code == http.StatusOK
}

func sshView(t *testing.T, f consistencyFixture, user *User, topic int64) (string, bool) {
	var name string
	if err := f.app.store.db.QueryRow("SELECT username FROM users WHERE id=?", user.ID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	m := wishModel{app: f.app, ctx: t.Context(), width: 400, height: 400, topicID: topic, boardID: 1, loading: true,
		account: func() (User, error) { return f.app.wishAccount(t.Context(), name) }}
	result, _ := m.load()().(wishResult)
	if result.err != nil || result.revoked {
		return "", false
	}
	updated, _ := m.Update(result)
	lines, _ := updated.(wishModel).threadLines(400)
	return strings.Join(lines, "\n"), true
}

func sshBoards(t *testing.T, f consistencyFixture, user *User) string {
	m := wishModel{app: f.app, ctx: t.Context(), width: 200, height: 200, loading: true,
		account: func() (User, error) { return f.app.wishAccount(t.Context(), "reader") }}
	if user != f.reader {
		t.Fatal("sshBoards reads as the reader")
	}
	updated, _ := m.Update(m.load()())
	return updated.(wishModel).View().Content
}

func recentView(t *testing.T, f consistencyFixture, user *User, _ int64) (string, bool) {
	w := sessionClient(t, f.app, user).request("GET", "/recent", nil, nil)
	return html.UnescapeString(w.Body.String()), w.Code == http.StatusOK
}

// archiveView unpacks the readable page and the manifest of an export.
func archiveView(t *testing.T, f consistencyFixture, user *User, path string) (page string, manifest exportManifest) {
	t.Helper()
	w := sessionClient(t, f.app, user).request("GET", path, nil, nil)
	requireStatus(t, w, http.StatusOK)
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range archive.File {
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		closeTest(t, r)
		if err != nil {
			t.Fatal(err)
		}
		switch file.Name {
		case "archive.html":
			page = html.UnescapeString(string(data))
		case "manifest.json":
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	return page, manifest
}

var regexpTags = regexp.MustCompile(`<[^>]*>`)

func stamp(user *User, unix int64) string {
	return displaytime.In(displayTimezone(user.Timezone)).Stamp(unix)
}

func TestViewsAgreeOnTimesInTheReadersZone(t *testing.T) {
	t.Parallel()
	f := newConsistencyFixture(t)
	for _, c := range []struct {
		name   string
		render view
	}{{"web", webView}, {"ssh", sshView}, {"recent", recentView}} {
		for _, user := range []*User{f.writer, f.reader, f.owner} {
			text, ok := c.render(t, f, user, f.topic)
			if !ok {
				t.Fatalf("%s refused %s", c.name, user.Timezone)
			}
			for _, want := range []string{stamp(user, f.created), stamp(user, f.edited)} {
				if !strings.Contains(text, want) {
					t.Errorf("%s for a reader in %s lacks %q", c.name, user.Timezone, want)
				}
			}
			for _, other := range []*User{f.writer, f.reader, f.owner} {
				if other.Timezone != user.Timezone && strings.Contains(text, stamp(other, f.created)) {
					t.Errorf("%s for a reader in %s shows the time in %s", c.name, user.Timezone, other.Timezone)
				}
			}
		}
	}
	// Archives show the exporting member's zone on the page and UTC in the
	// manifest.
	for _, c := range []struct {
		path string
		user *User
	}{{"/account/export", f.writer}, {"/community/export", f.owner}} {
		page, manifest := archiveView(t, f, c.user, c.path)
		for _, want := range []string{stamp(c.user, f.created), "edited " + stamp(c.user, f.edited)} {
			if !strings.Contains(page, want) {
				t.Errorf("%s page lacks %q", c.path, want)
			}
		}
		var found bool
		for _, p := range manifest.Posts {
			if p.ID == f.opening {
				found = p.CreatedAt == time.Unix(f.created, 0).UTC().Format(time.RFC3339) && p.EditedAt == time.Unix(f.edited, 0).UTC().Format(time.RFC3339)
			}
		}
		if !found {
			t.Errorf("%s manifest lost the UTC times of the opening post", c.path)
		}
	}
}

func TestViewsAgreeOnWhatEachMemberMaySee(t *testing.T) {
	t.Parallel()
	f := newConsistencyFixture(t)
	samReply, removedText := "Sam's reply before the break", "Something to take back"
	placeholder := postBody("", true, "")
	for _, c := range []struct {
		name   string
		render view
		// shows lists the texts this view must show the reader; hides those
		// it must not.
		shows, hides []string
	}{
		{"web", webView, []string{samReply, "Bring snacks; see Sam's post.", placeholder}, []string{removedText}},
		{"ssh", sshView, []string{samReply, "Bring snacks; see Sam's post.", placeholder}, []string{removedText}},
		{"recent", recentView, []string{samReply, "Secret party plans"}, []string{removedText, placeholder}},
	} {
		text, ok := c.render(t, f, f.reader, f.topic)
		if !ok {
			t.Fatalf("%s refused the reader", c.name)
		}
		for _, want := range c.shows {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not show the reader %q", c.name, want)
			}
		}
		for _, hidden := range c.hides {
			if strings.Contains(text, hidden) {
				t.Errorf("%s shows the reader %q", c.name, hidden)
			}
		}
		// The outsider cannot read the private board in any view.
		text, ok = c.render(t, f, f.outsider, f.topic)
		if c.name != "recent" && ok {
			t.Errorf("%s let an outsider open a private conversation", c.name)
		}
		for _, secret := range []string{"Secret party plans", samReply, "Bring snacks"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s showed an outsider %q", c.name, secret)
			}
		}
	}
	page, manifest := archiveView(t, f, f.owner, "/community/export")
	for _, want := range []string{samReply, "Bring snacks; see Sam's post.", "Supporting posts #2", placeholder} {
		if !strings.Contains(page, want) {
			t.Errorf("community archive lacks %q", want)
		}
	}
	if strings.Contains(page, removedText) {
		t.Error("community archive kept a removed post's text")
	}
	if len(manifest.Notes) != 1 || manifest.Notes[0].TopicID != f.topic || len(manifest.Notes[0].PostIDs) != 1 || manifest.Notes[0].PostIDs[0] != f.reply {
		t.Errorf("community manifest notes = %+v", manifest.Notes)
	}
	if page, manifest := archiveView(t, f, f.outsider, "/account/export"); strings.Contains(page, "Secret party plans") || len(manifest.Notes) != 0 {
		t.Error("an outsider's archive mentioned the private conversation or a thread note")
	}
}

func TestViewsAgreeOnArchivedBoards(t *testing.T) {
	t.Parallel()
	f := newConsistencyFixture(t)
	web, ok := webView(t, f, f.reader, f.archivedTopic)
	if !ok || !strings.Contains(web, "Archived board.") || strings.Contains(web, `id="reply"`) {
		t.Fatal("the browser does not mark an archived conversation read only")
	}
	ssh, ok := sshView(t, f, f.reader, f.archivedTopic)
	if !ok || !strings.Contains(ssh, wishArchived) {
		t.Fatalf("the SSH reader does not mark an archived conversation:\n%s", ssh)
	}
	if active, _ := sshView(t, f, f.reader, f.topic); strings.Contains(active, wishArchived) {
		t.Fatal("the SSH reader marked an active conversation archived")
	}
	if boards := sshBoards(t, f, f.reader); !strings.Contains(boards, "Last summer (archived)") || strings.Contains(boards, "Hidden planning room (archived)") {
		t.Fatalf("the SSH board list does not mark archived boards:\n%s", boards)
	}
	archive := sessionClient(t, f.app, f.reader).request("GET", "/archive", nil, nil)
	if !strings.Contains(archive.Body.String(), "Last summer") {
		t.Fatal("the browser's archive shelf lacks the archived board")
	}
	if recent, _ := recentView(t, f, f.reader, 0); strings.Contains(recent, "The old allotment") {
		t.Fatal("Recent shows an archived board, which it leaves out")
	}
}

func TestViewsAgreeOnPollsAndAnswers(t *testing.T) {
	t.Parallel()
	f := newConsistencyFixture(t)
	// Each fact as the browser and the SSH reader word it.
	type fact struct{ web, ssh string }
	for _, c := range []struct {
		user  *User
		facts []fact
	}{
		{f.reader, []fact{{"3 people have voted", "3 people have voted"}, {"Pasta (your vote) 1 vote, 33%", "Pasta: 1 vote, 33% (your vote)"},
			{"Curry <hot> 2 votes, 67%", "Curry <hot>: 2 votes, 67% ("}, {"3 coming, 1 maybe", "3 coming, 1 maybe"}, {"Your answer: Maybe", "Your answer: Maybe"}}},
		{f.writer, []fact{{"3 people have voted", "3 people have voted"}, {"Curry <hot> (your vote) 2 votes, 67%", "Curry <hot>: 2 votes, 67% (your vote)"},
			{"Pasta 1 vote, 33%", "Pasta: 1 vote, 33% ("}, {"3 coming, 1 maybe", "3 coming, 1 maybe"}, {"Your answer: Yes, with 2 guests", "Your answer: Yes, with 2 guests"}}},
	} {
		w := sessionClient(t, f.app, c.user).request("GET", fmt.Sprintf("/topics/%d", f.extras), nil, nil)
		requireStatus(t, w, http.StatusOK)
		// The browser lays the same facts out across elements.
		flat := strings.Join(strings.Fields(html.UnescapeString(regexpTags.ReplaceAllString(w.Body.String(), " "))), " ")
		ssh, ok := sshView(t, f, c.user, f.extras)
		if !ok {
			t.Fatal("SSH reader refused the poll")
		}
		for _, fact := range c.facts {
			if !strings.Contains(flat, fact.web) {
				t.Errorf("browser for %d lacks %q:\n%s", c.user.ID, fact.web, flat)
			}
			if !strings.Contains(ssh, fact.ssh) {
				t.Errorf("SSH reader for %d lacks %q:\n%s", c.user.ID, fact.ssh, ssh)
			}
		}
	}
	// Once the poll closes on time, both views say so.
	if _, err := f.app.store.db.Exec("UPDATE topic_polls SET closes_at=? WHERE topic_id=?", time.Now().Add(-time.Minute).Unix(), f.extras); err != nil {
		t.Fatal(err)
	}
	web, _ := webView(t, f, f.reader, f.extras)
	ssh, _ := sshView(t, f, f.reader, f.extras)
	if !strings.Contains(web, "Poll closed") || !strings.Contains(ssh, "Poll closed.") || strings.Contains(web, "Save vote") {
		t.Fatal("the views disagree that the poll closed")
	}
	page, _ := archiveView(t, f, f.owner, "/community/export")
	if !strings.Contains(page, "· closed "+stamp(f.owner, time.Now().Add(-time.Minute).Unix())) {
		t.Error("the archive says a poll that closed on time still closes")
	}
}
