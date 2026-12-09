// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var errThreadNote = errors.New("Use up to 3,000 characters and ten post links from this conversation.")

type threadNote struct {
	Body, PostLinks string
	Revision        int64
	CanEdit         bool
	Posts           []Post
}

func threadNoteData(ctx context.Context, q rowQuerier, topic Topic, reader *User) (threadNote, []int64, error) {
	var note threadNote
	var starter int64
	var raw string
	err := q.QueryRowContext(ctx, visibleTopics+`SELECT
 coalesce((SELECT author_id FROM posts WHERE topic_id=t.id ORDER BY id LIMIT 1),0),
 coalesce(n.body,''),coalesce(n.posts,'[]'),coalesce(n.revision,0)
 FROM visible_topics t LEFT JOIN thread_notes n ON n.topic_id=t.id WHERE t.id=?`,
		append(readerArgs(reader), topic.ID)...).Scan(&starter, &note.Body, &raw, &note.Revision)
	note.CanEdit = reader != nil && (reader.ID == starter || reader.Role == "owner") && boardWriteError(topic.BoardAccess, topic.BoardArchived) == nil
	var ids []int64
	if err == nil {
		err = json.Unmarshal([]byte(raw), &ids)
	}
	return note, ids, err
}

func (s *Store) threadNote(ctx context.Context, topic Topic, reader *User) (threadNote, error) {
	note, ids, err := threadNoteData(ctx, s.db, topic, reader)
	if err != nil {
		return note, err
	}
	var lines []string
	for _, id := range ids {
		p, err := s.Post(ctx, id, reader)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return note, err
		}
		if p.TopicID == topic.ID {
			note.Posts = append(note.Posts, p)
			lines = append(lines, p.URL())
		}
	}
	note.PostLinks = strings.Join(lines, "\n")
	return note, nil
}

func threadNoteIDs(raw string, topic int64) ([]int64, error) {
	ids := make([]int64, 0)
	seen := map[int64]bool{}
	for _, value := range strings.Fields(raw) {
		if u, err := url.Parse(value); err == nil && u.Path == fmt.Sprintf("/topics/%d", topic) && strings.HasPrefix(u.Fragment, "post-") {
			value = strings.TrimPrefix(u.Fragment, "post-")
		}
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id < 1 || len(ids) >= 10 && !seen[id] {
			return nil, errThreadNote
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func (s *Store) saveThreadNote(ctx context.Context, actor, topicID int64, body, links string, revision int64) error {
	body = strings.TrimSpace(body)
	ids, err := threadNoteIDs(links, topicID)
	if err != nil || !validText(body, 0, 3000) || body == "" && len(ids) != 0 {
		return errThreadNote
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := canWrite(ctx, tx, actor); err != nil {
		return err
	}
	user := &User{ID: actor}
	if err := tx.QueryRowContext(ctx, "SELECT role FROM users WHERE id=?", actor).Scan(&user.Role); err != nil {
		return err
	}
	topic, err := readTopic(ctx, tx, topicID, user)
	if err != nil {
		return err
	}
	note, _, err := threadNoteData(ctx, tx, topic, user)
	if err != nil {
		return err
	}
	if !note.CanEdit {
		return errReadOnly
	}
	if revision != note.Revision {
		return errEditConflict
	}
	for _, id := range ids {
		p, err := readPost(ctx, tx, id, user)
		if errors.Is(err, sql.ErrNoRows) || err == nil && p.TopicID != topicID {
			return errThreadNote
		}
		if err != nil {
			return err
		}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO thread_notes(topic_id,body,posts,revision) VALUES(?,?,?,1)
 ON CONFLICT(topic_id) DO UPDATE SET body=excluded.body,posts=excluded.posts,revision=thread_notes.revision+1`, topicID, body, string(raw)); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) saveThreadNote(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	revision, err := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	if err != nil || revision < 0 || len(r.PostForm["revision"]) != 1 || len(r.PostForm["body"]) != 1 || len(r.PostForm["posts"]) != 1 {
		a.fail(w, r, http.StatusBadRequest, errThreadNote.Error())
		return
	}
	err = a.store.saveThreadNote(r.Context(), state(r).User.ID, id, r.PostForm.Get("body"), r.PostForm.Get("posts"), revision)
	switch {
	case errors.Is(err, errEditConflict):
		a.fail(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, errThreadNote):
		a.fail(w, r, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		a.storeError(w, r, err)
	default:
		a.redirect(w, r, fmt.Sprintf("/topics/%d#thread-note", id))
	}
}
