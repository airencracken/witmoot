// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestUnreadRepliesUsePrivateReadingPositionAndBoardAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	r := sessionClient(t, f.app, f.reader)
	const path = "/recent/unread"
	ctx := t.Context()
	if _, err := s.saveBookmark(ctx, f.reader.ID, f.postID); err != nil {
		t.Fatal(err)
	}
	removed, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "A reply that will be removed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemovePost(ctx, f.owner.ID, removed, 0, false); err != nil {
		t.Fatal(err)
	}
	first, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Start here")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "And then here"); err != nil {
		t.Fatal(err)
	}
	// A reply by the reader never counts against their own unread total.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO posts(topic_id,author_id,body,created_at) VALUES (?,?,?,?)`,
		f.topicID, f.reader.ID, "My older reply", 100); err != nil {
		t.Fatal(err)
	}
	row := fmt.Sprintf("topic-%d", f.topicID)
	back := path + "#" + row
	postURL := (Post{ID: first, TopicID: f.topicID, Number: 3}).URL()
	detail := readingLink(postURL, path, row)
	w := r.request("GET", path, nil, nil)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(w.Body.String(), "2 unread") || !strings.Contains(w.Body.String(), html.EscapeString(detail)) {
		t.Fatalf("unread view did not start after bookmark or counted the wrong replies: %d %s", w.Code, w.Body)
	}
	requestPath, _, _ := strings.Cut(detail, "#")
	if w := r.request("GET", requestPath, nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="`+back+`"`) {
		t.Fatal("unread reply did not link back to its conversation row")
	}
	for _, user := range []*User{f.writer, f.outsider, nil} {
		w := sessionClient(t, f.app, user).request("GET", path, nil, nil)
		if strings.Contains(w.Body.String(), "Secret party plans") || (user == nil && w.Code != http.StatusSeeOther) {
			t.Fatalf("reader's progress was visible to another user: %d", w.Code)
		}
	}
	if err := s.saveReadingProgress(ctx, f.reader, f.topicID, first); err != nil {
		t.Fatal(err)
	}
	if w := r.request("GET", path, nil, nil); !strings.Contains(w.Body.String(), "1 unread") {
		t.Fatal("reading progress did not take precedence over the bookmark")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM board_members WHERE board_id=? AND user_id=?`, f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if w := r.request("GET", path, nil, nil); strings.Contains(w.Body.String(), "Secret party plans") ||
		!strings.Contains(w.Body.String(), "No unread replies") {
		t.Fatal("revoked board access leaked an unread conversation")
	}
	for _, bad := range []string{"0", "-1", "1000000000000000000000", "%3Cscript%3E"} {
		requireStatus(t, r.request("GET", path+"?page="+bad, nil, nil), http.StatusBadRequest)
	}
	requireStatus(t, r.post(path, url.Values{}), http.StatusMethodNotAllowed)
}

func TestReadingOpeningPostDoesNotAddResumeLink(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	r := sessionClient(t, f.app, f.reader)
	topic := fmt.Sprintf("/topics/%d", f.topicID)
	w := r.post(topic+"/reading-position", url.Values{"post": {fmt.Sprint(f.postID)}})
	requireStatus(t, w, http.StatusNoContent)
	w = r.request("GET", topic, nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), fmt.Sprintf(`data-read-through="%d"`, f.postID)) ||
		strings.Contains(w.Body.String(), "Resume reading") {
		t.Fatal("recording the opening post added redundant thread navigation")
	}
}

func TestUnreadRepliesPaginationAndArchive(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	ctx := t.Context()
	for range pageSize + 1 {
		topic, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "A thread with updates", "Opening text", AudienceMembers)
		if err != nil {
			t.Fatal(err)
		}
		first, err := s.latestTopicPost(ctx, topic, f.reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.saveReadingProgress(ctx, f.reader, topic, first.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Reply(ctx, topic, f.writer.ID, "A different member replied"); err != nil {
			t.Fatal(err)
		}
	}
	page, more, err := s.unreadConversations(ctx, f.reader, pageSize, 0)
	if err != nil || !more || len(page) != pageSize {
		t.Fatalf("unread first page: %d %v %v", len(page), more, err)
	}
	second, more, err := s.unreadConversations(ctx, f.reader, pageSize, pageSize)
	if err != nil || more || len(second) != 1 || second[0].First.ID >= page[len(page)-1].First.ID {
		t.Fatalf("unread second page was not in order: %+v %v %v", second, more, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE boards SET archived=1 WHERE id=?`, f.boardID); err != nil {
		t.Fatal(err)
	}
	if page, more, err := s.unreadConversations(ctx, f.reader, pageSize, 0); err != nil || more || len(page) != 0 {
		t.Fatal("archived board appeared in unread replies", page, more, err)
	}
}
