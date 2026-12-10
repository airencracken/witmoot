// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestTopicJumpUsesNewestReadablePostAndPreservesBackLink(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	store := f.app.store
	var last, previous int64
	for i := range pageSize {
		id, _, err := store.Reply(t.Context(), f.topicID, f.writer.ID, fmt.Sprintf("Reply %d", i+1))
		if err != nil {
			t.Fatal(err)
		}
		previous, last = last, id
	}
	path := fmt.Sprintf("/topics/%d", f.topicID)
	reader, outsider := sessionClient(t, f.app, f.reader), sessionClient(t, f.app, f.outsider)
	if page := reader.request(http.MethodGet, path, nil, nil); page.Code != 200 ||
		!strings.Contains(page.Body.String(), "Jump to latest post") {
		t.Fatal("thread does not offer a link to the latest post")
	}
	back := "/recent?page=2#recent-post-1"
	target := path + "/latest?" + url.Values{"return_to": {back}}.Encode()
	jump := reader.request(http.MethodGet, target, nil, nil)
	destination, err := url.Parse(jump.Header().Get("Location"))
	if jump.Code != http.StatusSeeOther || err != nil || destination.Path != path ||
		destination.Query().Get("page") != "2" || destination.Query().Get("return_to") != back ||
		destination.Fragment != fmt.Sprintf("post-%d", last) {
		t.Fatalf("latest jump did not reach page two with its origin: %d %v", jump.Code, destination)
	}
	if page := reader.request(http.MethodGet, destination.RequestURI(), nil, nil); page.Code != 200 ||
		!strings.Contains(page.Body.String(), "First post") || !strings.Contains(page.Body.String(), "#posts") {
		t.Fatal("subsequent page does not link back to the start")
	}
	requireStatus(t, outsider.request(http.MethodGet, target, nil, nil), http.StatusNotFound)
	requireStatus(t, reader.post(path+"/latest", url.Values{}), http.StatusMethodNotAllowed)
	if _, err := store.RemovePost(t.Context(), f.owner.ID, last, 0, false); err != nil {
		t.Fatal(err)
	}
	unsafeBack := path + "/latest?" + url.Values{"return_to": {"//example.org/elsewhere"}}.Encode()
	jump = reader.request(http.MethodGet, unsafeBack, nil, nil)
	if got := jump.Header().Get("Location"); got != fmt.Sprintf("%s?page=1#post-%d", path, previous) {
		t.Fatalf("jump accepted a forged origin or targeted a removed post: %q", got)
	}
}

func TestReadingProgressIsPrivateAndMonotonic(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	store := f.app.store
	ctx := t.Context()
	second, _, err := store.Reply(ctx, f.topicID, f.writer.ID, "One more post")
	if err != nil {
		t.Fatal(err)
	}
	otherTopic, err := store.CreateTopic(ctx, f.boardID, f.writer.ID, "Another conversation", "A separate reading position", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	topic := fmt.Sprintf("/topics/%d", f.topicID)
	action := topic + "/reading-position"
	reader := sessionClient(t, f.app, f.reader)
	outsider := sessionClient(t, f.app, f.outsider)
	writer := sessionClient(t, f.app, f.writer)
	readerPost := func(postID int64) url.Values { return url.Values{"post": {fmt.Sprint(postID)}} }

	if thread := reader.request(http.MethodGet, topic, nil, nil); thread.Code != 200 ||
		!strings.Contains(thread.Body.String(), `data-reading-position="`+action+`"`) ||
		strings.Contains(thread.Body.String(), "Bookmark here") || strings.Contains(thread.Body.String(), "Resume reading") {
		t.Fatal("new threads should track progress without per-post bookmark forms")
	}
	requireStatus(t, reader.request(http.MethodGet, action, nil, nil), http.StatusMethodNotAllowed)
	requireStatus(t, reader.request(http.MethodPost, action, url.Values{"csrf": {"incorrect"}, "post": {fmt.Sprint(second)}}, nil), http.StatusForbidden)
	requireStatus(t, outsider.post(action, readerPost(second)), http.StatusNotFound)
	for _, input := range []url.Values{nil, {"post": {"0"}}, {"post": {"not-an-id"}}, {"post": {"1", "2"}}, {"post": {"1 OR 1=1"}}} {
		requireStatus(t, reader.post(action, input), http.StatusBadRequest)
	}
	requireStatus(t, reader.post(fmt.Sprintf("/topics/%d/reading-position", otherTopic), readerPost(second)), http.StatusNotFound)
	requireStatus(t, reader.post(action, readerPost(second)), http.StatusNoContent)
	requireStatus(t, reader.post(action, readerPost(f.postID)), http.StatusNoContent)
	progress, err := store.readingProgress(ctx, f.reader, f.topicID)
	if err != nil || progress.ID != second || progress.Number != 2 {
		t.Fatalf("progress moved backwards: %+v, %v", progress, err)
	}
	content := reader.request(http.MethodGet, topic, nil, nil).Body.String()
	if !strings.Contains(content, fmt.Sprintf(`href="%s?page=1#post-%d"`, topic, second)) || strings.Count(content, "Resume reading") != 1 {
		t.Fatal("returning reader did not get one resume link to the saved post")
	}
	if content := writer.request(http.MethodGet, topic, nil, nil).Body.String(); strings.Contains(content, "Resume reading") {
		t.Fatal("another member saw the reader's progress")
	}
	if _, err := store.RemovePost(ctx, f.owner.ID, second, 0, false); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, reader.post(action, readerPost(second)), http.StatusNotFound)
	progress, err = store.readingProgress(ctx, f.reader, f.topicID)
	if err != nil || progress.ID != f.postID {
		t.Fatalf("removed post should fall back to the previous visible post: %+v, %v", progress, err)
	}
	if _, err := store.db.Exec(`DELETE FROM board_members WHERE user_id=? AND board_id=?`, f.reader.ID, f.boardID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.readingProgress(ctx, f.reader, f.topicID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("revoked board access still exposes progress", err)
	}
}

func TestReadingProgressConcurrentUpdatesAndAccountDeletion(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	store := f.app.store
	ctx := t.Context()
	ids := make([]int64, 6)
	for i := range ids {
		id, _, err := store.Reply(ctx, f.topicID, f.writer.ID, "Another post")
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	var tasks sync.WaitGroup
	for _, id := range ids {
		tasks.Go(func() {
			if err := store.saveReadingProgress(ctx, f.reader, f.topicID, id); err != nil {
				t.Error(err)
			}
		})
	}
	tasks.Wait()
	progress, err := store.readingProgress(ctx, f.reader, f.topicID)
	if err != nil || progress.ID != ids[len(ids)-1] {
		t.Fatalf("concurrent updates did not keep the furthest post: %+v, %v", progress, err)
	}
	account, hash, err := store.Credentials(ctx, "reader")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAccount(ctx, account.ID, account.Username, hash); err != nil {
		t.Fatal(err)
	}
	if err := store.saveReadingProgress(ctx, f.reader, f.topicID, ids[0]); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an in-flight save recreated a deleted account's reading position: %v", err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM reading_progress WHERE user_id=?`, f.reader.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted account retained a reading position: count=%d, %v", count, err)
	}
}

func TestReadingProgressMigrationKeepsExistingBookmarks(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "witmoot.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	for i, name := range migrationFiles[:24] {
		body, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.Exec(string(body) + fmt.Sprintf("; PRAGMA user_version=%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.Exec(`INSERT INTO users(id,username,password_hash,role,created_at) VALUES(1,'reader','hash','member',1);
		INSERT INTO topics(id,board_id,author_id,title,created_at,updated_at,audience) VALUES(1,1,1,'Kept conversation',1,1,'members');
		INSERT INTO posts(id,topic_id,author_id,body,created_at) VALUES(1,1,1,'Kept message',1);
		INSERT INTO reading_bookmarks VALUES(1,1,1,1)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, migrated)
	user := &User{ID: 1, Role: "member"}
	if post, err := migrated.bookmark(t.Context(), user, 1); err != nil || post.ID != 1 {
		t.Fatalf("existing bookmark changed during migration: %+v, %v", post, err)
	}
	if err := migrated.saveReadingProgress(t.Context(), user, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := migrated.db.Exec(`INSERT INTO reading_progress(user_id,topic_id,post_id) VALUES(99999,1,1)`); err == nil {
		t.Fatal("reading progress allows rows for nonexistent users")
	}
}
