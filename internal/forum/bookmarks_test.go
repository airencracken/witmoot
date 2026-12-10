package forum

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestReadingBookmarksArePrivateAndRespectBoardAccess(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := sessionClient(t, f.app, f.reader)
	other := sessionClient(t, f.app, f.writer)
	outsider := sessionClient(t, f.app, f.outsider)
	action := fmt.Sprintf("/posts/%d/bookmark", f.postID)
	topic := fmt.Sprintf("/topics/%d", f.topicID)
	requireStatus(t, reader.request("GET", action, nil, nil), http.StatusMethodNotAllowed)
	requireStatus(t, reader.request("POST", action, url.Values{"csrf": {"invalid"}}, nil), http.StatusForbidden)
	requireStatus(t, outsider.post(action, nil), http.StatusNotFound)
	requireStatus(t, reader.post(action, nil), http.StatusSeeOther)
	requireStatus(t, reader.post(action, nil), http.StatusSeeOther)
	for _, target := range []string{"/bookmarks", topic} {
		got := reader.request("GET", target, nil, nil)
		requireStatus(t, got, http.StatusOK)
		if !strings.Contains(got.Body.String(), fmt.Sprintf("%s?page=1", topic)) || !strings.Contains(got.Body.String(), fmt.Sprintf("#post-%d", f.postID)) {
			t.Fatal("resume link did not point to the bookmarked post")
		}
		if got = other.request("GET", target, nil, nil); strings.Contains(got.Body.String(), "Resume reading") {
			t.Fatal("another member can see the bookmark")
		}
	}
	requireStatus(t, other.post(topic+"/bookmark/remove", nil), http.StatusSeeOther)
	if got := reader.request("GET", "/bookmarks", nil, nil); !strings.Contains(got.Body.String(), "Secret party plans") {
		t.Fatal("another member removed the bookmark")
	}
	if _, err := f.app.store.db.Exec("DELETE FROM board_members WHERE board_id=? AND user_id=?", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if got := reader.request("GET", "/bookmarks", nil, nil); strings.Contains(got.Body.String(), "Secret party plans") {
		t.Fatal("the bookmark list exposed a conversation after access was revoked")
	}
	requireStatus(t, reader.post(topic+"/bookmark/remove", nil), http.StatusSeeOther)
	if _, err := f.app.store.bookmark(t.Context(), f.reader, f.topicID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("bookmark remained after removal", err)
	}
}

func TestReadingBookmarkMovesToTheCorrectPageAndRequiresExistingParents(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	ctx := t.Context()
	var last int64
	for range pageSize {
		var err error
		last, _, err = f.app.store.Reply(ctx, f.topicID, f.writer.ID, "Another reply")
		if err != nil {
			t.Fatal(err)
		}
	}
	reader := sessionClient(t, f.app, f.reader)
	requireStatus(t, reader.post(fmt.Sprintf("/posts/%d/bookmark", f.postID), nil), http.StatusSeeOther)
	moved := reader.post(fmt.Sprintf("/posts/%d/bookmark", last), nil)
	requireStatus(t, moved, http.StatusSeeOther)
	want := fmt.Sprintf("/topics/%d?page=2#post-%d", f.topicID, last)
	if moved.Header().Get("Location") != want {
		t.Fatal("bookmark returned the wrong page", moved.Header().Get("Location"))
	}
	bookmarks, more, err := f.app.store.bookmarks(ctx, f.reader, 1)
	if err != nil || more || len(bookmarks) != 1 || bookmarks[0].URL() != want {
		t.Fatal("moving the bookmark did not replace the original", bookmarks, more, err)
	}
	if _, err := f.app.store.db.ExecContext(ctx, "INSERT INTO reading_bookmarks VALUES(99999,?,?,0)", f.topicID, last); err == nil {
		t.Fatal("bookmark accepted an unknown reader")
	}
	if _, err := f.app.store.db.ExecContext(ctx, "INSERT INTO reading_bookmarks VALUES(?,?,99999,0)", f.writer.ID, f.topicID); err == nil {
		t.Fatal("bookmark accepted an unknown post")
	}
}
