// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	// draftLifetime is how long an untouched draft is kept.
	draftLifetime = 30 * 24 * time.Hour
	// draftLimit caps how many drafts one member keeps, so autosave cannot
	// fill the database.
	draftLimit = 200
)

var (
	errDraftLimit = userError("You have 200 saved drafts. Post or discard some before saving another.")
	errDraftSize  = userError("A draft holds a title of up to 160 characters and up to 20,000 characters of text.")
)

// draft is a member's unsent reply (TopicID set) or new conversation
// (BoardID set).
type draft struct {
	TopicID, BoardID int64
	Title, Body      string
	UpdatedAt        int64
}

// draftTarget names the conversation or board a draft belongs to.
type draftTarget struct {
	topic, board int64
}

func (t draftTarget) where() (string, int64) {
	if t.topic != 0 {
		return "topic_id", t.topic
	}
	return "board_id", t.board
}

func draftCutoff(now time.Time) int64 { return now.Add(-draftLifetime).Unix() }

// draftWritable reports whether the member may still post where the draft
// would go: read the conversation or board and write on its board. An
// archived board keeps its drafts, since an owner can restore it.
func draftWritable(ctx context.Context, q rowQuerier, user User, target draftTarget) (bool, error) {
	mode, err := readMode(ctx, q)
	if err != nil {
		return false, err
	}
	if !(requestState{User: &user, Mode: mode}).canPost() {
		return false, nil
	}
	board := target.board
	if target.topic != 0 {
		topic, err := readTopic(ctx, q, target.topic, &user)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		board = topic.BoardID
	}
	b, err := readBoard(ctx, q, board, &user)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && b.Access == "write", err
}

// saveDraft stores a draft, or removes it when both fields are empty.
func (s *Store) saveDraft(ctx context.Context, user User, target draftTarget, title, body string) error {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	if target.topic != 0 && title != "" || !validText(title, 0, topicTitleLimit) || !validText(body, 0, postBodyLimit) {
		return errDraftSize
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := requireActive(ctx, tx, user.ID); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT role FROM users WHERE id=?", user.ID).Scan(&user.Role); err != nil {
		return err
	}
	writable, err := draftWritable(ctx, tx, user, target)
	if err != nil {
		return err
	}
	if !writable {
		return sql.ErrNoRows
	}
	now := time.Now()
	if _, err := tx.ExecContext(ctx, "DELETE FROM drafts WHERE updated_at < ?", draftCutoff(now)); err != nil {
		return err
	}
	column, id := target.where()
	if posted, err := justPosted(ctx, tx, user.ID, target, title, body, now); err != nil || posted {
		return err
	}
	if title == "" && body == "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM drafts WHERE user_id=? AND "+column+"=?", user.ID, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM drafts WHERE user_id=? AND NOT ("+column+" IS ?)", user.ID, id).Scan(&count); err != nil {
		return err
	}
	if count >= draftLimit {
		return errDraftLimit
	}
	result, err := tx.ExecContext(ctx, "UPDATE drafts SET title=?, body=?, updated_at=? WHERE user_id=? AND "+column+"=?", title, body, now.Unix(), user.ID, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO drafts(user_id,"+column+",title,body,updated_at) VALUES(?,?,?,?,?)", user.ID, id, title, body, now.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// justPosted reports whether the member posted this text here in the last
// few minutes. An autosave already on its way when the post was sent must
// not bring back the draft the post removed.
func justPosted(ctx context.Context, q rowQuerier, userID int64, target draftTarget, title, body string, now time.Time) (bool, error) {
	since := now.Add(-5 * time.Minute).Unix()
	var found int
	var err error
	if target.topic != 0 {
		err = q.QueryRowContext(ctx, "SELECT count(*) FROM posts WHERE topic_id=? AND author_id=? AND body=? AND created_at>=?", target.topic, userID, body, since).Scan(&found)
	} else {
		err = q.QueryRowContext(ctx, `SELECT count(*) FROM topics t JOIN posts p ON p.topic_id=t.id
 WHERE t.board_id=? AND t.title=? AND p.author_id=? AND p.body=? AND p.created_at>=?`, target.board, title, userID, body, since).Scan(&found)
	}
	return found > 0, err
}

// loadDraft returns the member's unexpired draft for a target, dropping it
// instead if they can no longer post there.
func (s *Store) loadDraft(ctx context.Context, user *User, target draftTarget) (draft, error) {
	column, id := target.where()
	var d draft
	var topic, board sql.NullInt64
	var draftID int64
	err := s.db.QueryRowContext(ctx, "SELECT id,topic_id,board_id,title,body,updated_at FROM drafts WHERE user_id=? AND "+column+"=? AND updated_at>=?",
		user.ID, id, draftCutoff(time.Now())).Scan(&draftID, &topic, &board, &d.Title, &d.Body, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return draft{}, nil
	}
	if err != nil {
		return draft{}, err
	}
	kept, err := s.keepDrafts(ctx, []draftEntry{{id: draftID, user: *user, target: target, active: true}})
	if err != nil || !kept[draftID] {
		return draft{}, err
	}
	d.TopicID, d.BoardID = topic.Int64, board.Int64
	return d, nil
}

func (s *Store) discardDraft(ctx context.Context, userID int64, target draftTarget) error {
	column, id := target.where()
	_, err := s.db.ExecContext(ctx, "DELETE FROM drafts WHERE user_id=? AND "+column+"=?", userID, id)
	return err
}

// deleteDraft removes a draft inside the transaction that posts it.
func deleteDraft(ctx context.Context, tx *sql.Tx, userID int64, target draftTarget) error {
	column, id := target.where()
	_, err := tx.ExecContext(ctx, "DELETE FROM drafts WHERE user_id=? AND "+column+"=?", userID, id)
	return err
}

type draftEntry struct {
	id     int64
	user   User
	target draftTarget
	active bool
}

// keepDrafts checks each draft's author can still post where it goes and
// deletes those they cannot. The checks read outside a transaction, so a
// sweep never holds the write lock while it works; each deletion is
// confirmed again inside its own short transaction.
func (s *Store) keepDrafts(ctx context.Context, entries []draftEntry) (map[int64]bool, error) {
	kept := make(map[int64]bool, len(entries))
	for _, e := range entries {
		ok := e.active
		if ok {
			var err error
			if ok, err = draftWritable(ctx, s.db, e.user, e.target); err != nil {
				return nil, err
			}
		}
		if ok {
			kept[e.id] = true
			continue
		}
		if err := s.dropDraft(ctx, e); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

func (s *Store) dropDraft(ctx context.Context, e draftEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var active bool
	err = tx.QueryRowContext(ctx, "SELECT u.suspended=0 AND u.deleted=0 AND u.join_nonce IS NULL,u.role FROM drafts d JOIN users u ON u.id=d.user_id WHERE d.id=?", e.id).Scan(&active, &e.user.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if active {
		writable, err := draftWritable(ctx, tx, e.user, e.target)
		if err != nil || writable {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM drafts WHERE id=?", e.id); err != nil {
		return err
	}
	return tx.Commit()
}

// purgeDrafts deletes expired drafts and the drafts members can no longer
// post, for one member or, with userID 0, for everyone. Drafts are shown
// only to their author and every view of one checks it first, so a draft
// whose access has gone is never shown again; this reclaims the space.
func (s *Store) purgeDrafts(ctx context.Context, userID int64) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM drafts WHERE updated_at < ?", draftCutoff(time.Now())); err != nil {
		return err
	}
	entries, err := collect(ctx, s.db, `SELECT d.id,u.id,u.role,u.suspended=0 AND u.deleted=0,coalesce(d.topic_id,0),coalesce(d.board_id,0)
 FROM drafts d JOIN users u ON u.id=d.user_id WHERE ?=0 OR d.user_id=?`, []any{userID, userID}, func(rows *sql.Rows) (e draftEntry, err error) {
		return e, rows.Scan(&e.id, &e.user.ID, &e.user.Role, &e.active, &e.target.topic, &e.target.board)
	})
	if err != nil {
		return err
	}
	_, err = s.keepDrafts(ctx, entries)
	return err
}

// draftTopics returns which of the given conversations hold the member's
// reply draft.
func (s *Store) draftTopics(ctx context.Context, user *User, topics []int64) (map[int64]bool, error) {
	found := map[int64]bool{}
	if user == nil || len(topics) == 0 {
		return found, nil
	}
	args := []any{user.ID, draftCutoff(time.Now())}
	for _, id := range topics {
		args = append(args, id)
	}
	entries, err := collect(ctx, s.db, "SELECT id,topic_id FROM drafts WHERE user_id=? AND updated_at>=? AND topic_id IN (?"+strings.Repeat(",?", len(topics)-1)+")", args, func(rows *sql.Rows) (e draftEntry, err error) {
		e.user, e.active = *user, true
		return e, rows.Scan(&e.id, &e.target.topic)
	})
	if err != nil {
		return nil, err
	}
	kept, err := s.keepDrafts(ctx, entries)
	for _, e := range entries {
		found[e.target.topic] = kept[e.id]
	}
	return found, err
}

// memberDrafts lists a member's drafts for their account archive, with the
// conversation or board they belong to.
func (s *Store) memberDrafts(ctx context.Context, user *User) ([]exportDraft, error) {
	if err := s.purgeDrafts(ctx, user.ID); err != nil {
		return nil, err
	}
	return collect(ctx, s.db, `SELECT coalesce(d.topic_id,0),coalesce(d.board_id,0),coalesce(t.title,b.name,''),d.title,d.body,d.updated_at
 FROM drafts d LEFT JOIN topics t ON t.id=d.topic_id LEFT JOIN boards b ON b.id=d.board_id
 WHERE d.user_id=? AND d.updated_at>=? ORDER BY d.updated_at DESC,d.id DESC`, []any{user.ID, draftCutoff(time.Now())}, func(rows *sql.Rows) (d exportDraft, err error) {
		var updated int64
		err = rows.Scan(&d.TopicID, &d.BoardID, &d.Where, &d.Title, &d.Body, &updated)
		d.UpdatedAt = exportStamp(updated)
		return d, err
	})
}

// exportDraft is a draft in the account archive.
type exportDraft struct {
	TopicID   int64  `json:"topic_id,omitempty"`
	BoardID   int64  `json:"board_id,omitempty"`
	Where     string `json:"where"`
	Title     string `json:"title,omitempty"`
	Body      string `json:"body"`
	UpdatedAt string `json:"updated_at"`
}

// SweepDrafts removes expired drafts and those whose author lost access. The
// server runs it periodically.
func (s *Store) SweepDrafts(ctx context.Context) error { return s.purgeDrafts(ctx, 0) }

// draftRequest reads the target from the route.
func draftRoute(r *http.Request) draftTarget {
	if strings.HasPrefix(r.URL.Path, "/topics/") {
		return draftTarget{topic: pathID(r)}
	}
	return draftTarget{board: pathID(r)}
}

func (t draftTarget) formURL() string {
	if t.topic != 0 {
		return fmt.Sprintf("/topics/%d", t.topic)
	}
	return fmt.Sprintf("/boards/%d/new", t.board)
}

// draftSignedIn answers an autosave from a signed-out page with a status
// line instead of navigating away from what the member is typing.
func (a *App) draftSignedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("HX-Request") == "true" && !state(r).canPost() {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			if _, err := w.Write([]byte("Not saved: sign in again to keep a draft.")); err != nil {
				slog.Debug("response interrupted", "error", err)
			}
			return
		}
		a.private(next)(w, r)
	}
}

// saveDraftHandler stores the form's text. Autosave gets a status line back;
// the Save draft button without JavaScript returns to the form.
func (a *App) saveDraftHandler(w http.ResponseWriter, r *http.Request) {
	target := draftRoute(r)
	for _, field := range []string{"title", "body"} {
		if len(r.PostForm[field]) > 1 {
			a.fail(w, r, http.StatusBadRequest, "Send each field once.")
			return
		}
	}
	err := a.store.saveDraft(r.Context(), *state(r).User, target, r.PostForm.Get("title"), r.PostForm.Get("body"))
	htmx := r.Header.Get("HX-Request") == "true"
	switch {
	case err == nil && htmx:
		a.draftStatus(w, r, http.StatusOK, "Draft saved "+(Page{timezone: displayTimezone(state(r).User.Timezone)}).clock(time.Now().Unix()))
	case err == nil:
		a.redirect(w, r, target.formURL()+"?draft=saved#"+draftAnchor(target))
	case errors.Is(err, errDraftLimit) || errors.Is(err, errDraftSize):
		if htmx {
			a.draftStatus(w, r, http.StatusUnprocessableEntity, "Not saved: "+err.Error())
			return
		}
		a.fail(w, r, http.StatusUnprocessableEntity, err.Error())
	default:
		a.storeError(w, r, err)
	}
}

func draftAnchor(t draftTarget) string {
	if t.topic != 0 {
		return "reply"
	}
	return "body"
}

func (a *App) draftStatus(w http.ResponseWriter, r *http.Request, status int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(template.HTMLEscapeString(text))); err != nil {
		slog.Debug("response interrupted", "path", loggedPath(r), "error", err)
	}
}

func (a *App) discardDraftHandler(w http.ResponseWriter, r *http.Request) {
	target := draftRoute(r)
	if err := a.store.discardDraft(r.Context(), state(r).User.ID, target); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, target.formURL()+"?draft=discarded#"+draftAnchor(target))
}

// keepFailedDraft saves what a member submitted when the post could not be
// made, so nothing typed is lost even without JavaScript. It reports a
// sentence for the form, or "" when nothing was saved.
func (a *App) keepFailedDraft(r *http.Request, target draftTarget, title, body string) string {
	user := state(r).User
	if user == nil || strings.TrimSpace(title) == "" && strings.TrimSpace(body) == "" {
		return ""
	}
	if err := a.store.saveDraft(r.Context(), *user, target, title, body); err != nil {
		if !errors.Is(err, errDraftSize) && !errors.Is(err, errDraftLimit) && !errors.Is(err, sql.ErrNoRows) {
			slog.Error("save draft after a failed post", "error", err)
		}
		return ""
	}
	return "Your text is saved as a draft."
}

// clock is the time of day in the reader's zone, for "Draft saved 14:05".
func (p Page) clock(unix int64) string {
	location := p.timezone
	if location == nil {
		location = time.UTC
	}
	return time.Unix(unix, 0).In(location).Format("15:04")
}

// draftNotice explains the draft state named in the URL after a redirect.
func draftNotice(r *http.Request) string {
	switch r.URL.Query().Get("draft") {
	case "saved":
		return "Draft saved. Only you can see it, and it is kept for 30 days."
	case "discarded":
		return "Draft discarded."
	}
	return ""
}
