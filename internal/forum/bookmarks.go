package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

type readingBookmark struct {
	Post
	Title string
}

func (s *Store) saveBookmark(ctx context.Context, userID, postID int64) (Post, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Post{}, err
	}
	defer rollback(tx)
	if _, err := canWrite(ctx, tx, userID); err != nil {
		return Post{}, err
	}
	user := User{ID: userID}
	if err := tx.QueryRowContext(ctx, "SELECT role FROM users WHERE id=?", userID).Scan(&user.Role); err != nil {
		return Post{}, err
	}
	post, err := readPost(ctx, tx, postID, &user)
	if err != nil {
		return Post{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO reading_bookmarks(user_id,topic_id,post_id,saved_at) VALUES(?,?,?,?)
		ON CONFLICT(user_id,topic_id) DO UPDATE SET post_id=excluded.post_id,saved_at=excluded.saved_at`,
		userID, post.TopicID, post.ID, time.Now().Unix())
	if err != nil {
		return Post{}, err
	}
	return post, tx.Commit()
}

func (s *Store) bookmark(ctx context.Context, user *User, topicID int64) (Post, error) {
	var postID int64
	err := s.db.QueryRowContext(ctx, "SELECT post_id FROM reading_bookmarks WHERE user_id=? AND topic_id=?",
		user.ID, topicID).Scan(&postID)
	if err != nil {
		return Post{}, err
	}
	return s.Post(ctx, postID, user)
}

func (s *Store) bookmarks(ctx context.Context, user *User, page int) ([]readingBookmark, bool, error) {
	rows, err := s.db.QueryContext(ctx, visibleTopics+`
		SELECT t.title,p.id,p.topic_id,
		(SELECT count(*) FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<=p.id)
		FROM reading_bookmarks b JOIN visible_topics t ON t.id=b.topic_id
		JOIN posts p ON p.topic_id=t.id AND p.id=b.post_id
		WHERE b.user_id=? AND p.removed=0
		ORDER BY b.saved_at DESC,t.id DESC LIMIT ? OFFSET ?`,
		append(readerArgs(user), user.ID, pageSize+1, (page-1)*pageSize)...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var bookmarks []readingBookmark
	for rows.Next() {
		var b readingBookmark
		if err := rows.Scan(&b.Title, &b.ID, &b.TopicID, &b.Number); err != nil {
			return nil, false, err
		}
		bookmarks = append(bookmarks, b)
	}
	return bookmarks[:min(len(bookmarks), pageSize)], len(bookmarks) > pageSize, rows.Err()
}

func (a *App) showBookmarks(w http.ResponseWriter, r *http.Request) {
	page, err := pageNumber(r)
	if err != nil {
		a.fail(w, r, 400, "That page number is not valid.")
		return
	}
	bookmarks, more, err := a.store.bookmarks(r.Context(), state(r).User, page)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	p := Page{View: "bookmarks", Title: "Bookmarks", Bookmarks: bookmarks}
	pagination(r, &p, page, more)
	a.render(w, r, http.StatusOK, p)
}

func (a *App) saveReadingPlace(w http.ResponseWriter, r *http.Request) {
	post, err := a.store.saveBookmark(r.Context(), state(r).User.ID, pathID(r))
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	a.redirect(w, r, post.URL())
}

func (a *App) removeReadingPlace(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	if id < 1 {
		a.storeError(w, r, sql.ErrNoRows)
		return
	}
	_, err := a.store.db.ExecContext(r.Context(), "DELETE FROM reading_bookmarks WHERE user_id=? AND topic_id=?",
		state(r).User.ID, id)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, bookmarkListReturn(r.PostForm.Get("return_to")))
}

func (a *App) resumeLink(r *http.Request, topicID int64) (string, error) {
	user := state(r).User
	if user == nil {
		return "", nil
	}
	post, err := a.store.bookmark(r.Context(), user, topicID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load bookmark: %w", err)
	}
	return post.URL(), nil
}
