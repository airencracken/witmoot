// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
)

func (s *Store) saveReadingProgress(ctx context.Context, reader *User, topicID, postID int64) error {
	// Concurrent tabs and rereads cannot move a reading position backwards.
	result, err := s.db.ExecContext(ctx, visibleTopics+`
		INSERT INTO reading_progress(user_id, topic_id, post_id)
		SELECT account.id,p.topic_id,p.id FROM posts p JOIN visible_topics t ON t.id=p.topic_id
		JOIN users account ON account.id=? AND account.deleted=0
		WHERE p.topic_id=? AND p.id=? AND p.removed=0
		ON CONFLICT(user_id,topic_id) DO UPDATE SET post_id=max(reading_progress.post_id,excluded.post_id)`,
		append(readerArgs(reader), reader.ID, topicID, postID)...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) readingProgress(ctx context.Context, reader *User, topicID int64) (Post, error) {
	var post Post
	// If the post was removed, resume at the nearest earlier visible post.
	err := s.db.QueryRowContext(ctx, visibleTopics+`
		SELECT p.id,p.topic_id,(SELECT count(*) FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<=p.id)
		FROM reading_progress progress JOIN visible_topics t ON t.id=progress.topic_id
		JOIN posts p ON p.topic_id=progress.topic_id AND p.id<=progress.post_id AND p.removed=0
		WHERE progress.user_id=? AND progress.topic_id=? ORDER BY p.id DESC LIMIT 1`,
		append(readerArgs(reader), reader.ID, topicID)...).Scan(&post.ID, &post.TopicID, &post.Number)
	return post, err
}

func (a *App) rememberReadingPosition(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		a.fail(w, r, http.StatusBadRequest, "That reading position is not valid.")
		return
	}
	topicID := pathID(r)
	postID, err := strconv.ParseInt(r.PostForm.Get("post"), 10, 64)
	if err != nil || topicID < 1 || postID < 1 || len(r.PostForm["post"]) != 1 {
		a.fail(w, r, http.StatusBadRequest, "That reading position is not valid.")
		return
	}
	if err := a.store.saveReadingProgress(r.Context(), state(r).User, topicID, postID); err != nil {
		a.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
