// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxMentions caps the names one post can mention. Names past the cap are
// ignored, so a long list cannot notify a whole community.
const maxMentions = 10

// parseMentions returns the distinct lowercase names a post mentions, in the
// order they first appear. It is deliberately conservative: an @name counts
// only after the start of the text, whitespace or an opening bracket or
// quote, never inside a code span, a web address or an email address, and
// never when it runs on into something that looks like a domain or a path.
func parseMentions(body string) []string {
	var names []string
	for _, segment := range segments(withoutCode(body)) {
		if segment.URL != "" {
			continue
		}
		text := segment.Text
		for i := 0; i < len(text); i++ {
			if text[i] != '@' || !mentionCanStart(text[:i]) {
				continue
			}
			end := i + 1
			for end < len(text) && isUsernameByte(text[end]) {
				end++
			}
			name := text[i+1 : end]
			if len(name) < 3 || len(name) > 24 || !mentionEnds(text[end:]) {
				i = end - 1
				continue
			}
			if name = strings.ToLower(name); !slices.Contains(names, name) {
				names = append(names, name)
				if len(names) == maxMentions {
					return names
				}
			}
			i = end - 1
		}
	}
	return names
}

func isUsernameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// mentionCanStart reports whether an @ after before begins a mention.
func mentionCanStart(before string) bool {
	if before == "" {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(before)
	return unicode.IsSpace(r) || strings.ContainsRune(`([{"'“‘`, r)
}

// mentionEnds reports whether the text after a name ends the mention. A dot
// or colon followed by more of a word, a slash, or another @ means the name
// is part of an address.
func mentionEnds(after string) bool {
	if after == "" {
		return true
	}
	switch after[0] {
	case '@', '/', '\\', '+', '=', '&', '%', '#':
		return false
	case '.', ':':
		if len(after) > 1 {
			next, _ := utf8.DecodeRuneInString(after[1:])
			return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '/'
		}
	}
	return true
}

// withoutCode blanks out code spans and fenced blocks, matching runs of
// backticks the way Markdown does: a run opens a span that the next run of
// the same length closes. An unclosed run is ordinary text.
func withoutCode(body string) string {
	out := []byte(body)
	for i := 0; i < len(body); {
		if body[i] != '`' {
			i++
			continue
		}
		run := i
		for run < len(body) && body[run] == '`' {
			run++
		}
		fence := body[i:run]
		closing := -1
		for j := run; j < len(body); {
			k := strings.Index(body[j:], fence)
			if k < 0 {
				break
			}
			k += j
			end := k + len(fence)
			if (k == 0 || body[k-1] != '`') && (end == len(body) || body[end] != '`') {
				closing = k
				break
			}
			for end < len(body) && body[end] == '`' {
				end++
			}
			j = end
		}
		if closing < 0 {
			i = run
			continue
		}
		for j := run; j < closing; j++ {
			out[j] = ' '
		}
		i = closing + len(fence)
	}
	return string(out)
}

// canReadTopic reports whether user can read the conversation under the
// forum's current mode and their board and audience permissions.
func canReadTopic(ctx context.Context, q rowQuerier, user User, topicID int64) (bool, error) {
	mode, err := readMode(ctx, q)
	if err != nil {
		return false, err
	}
	if !(requestState{User: &user, Mode: mode}).canRead() {
		return false, nil
	}
	var found int
	err = q.QueryRowContext(ctx, visibleTopics+"SELECT 1 FROM visible_topics WHERE id=?", append(readerArgs(&user), topicID)...).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// recordMentions notifies the members a post newly mentions, inside the
// transaction that writes the post. previous is the body before an edit, so
// only names the edit adds are notified; names an edit takes out lose their
// unread mention. A member is notified only if they are active, have
// mentions on, are not the author and can read the conversation. Nothing
// tells the author who was or was not notified, so a mention cannot reveal
// the conversation to someone who cannot read it.
func recordMentions(ctx context.Context, tx *sql.Tx, postID, topicID, authorID int64, body, previous string) error {
	names := parseMentions(body)
	before := parseMentions(previous)
	if dropped := slices.DeleteFunc(slices.Clone(before), func(name string) bool { return slices.Contains(names, name) }); len(dropped) > 0 {
		for _, name := range dropped {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mentions WHERE post_id=? AND read_at IS NULL
 AND user_id=(SELECT id FROM users WHERE username=? COLLATE NOCASE)`, postID, name); err != nil {
				return err
			}
		}
	}
	now := time.Now().Unix()
	for _, name := range names {
		if slices.Contains(before, name) {
			continue
		}
		var member User
		err := tx.QueryRowContext(ctx, `SELECT id,role FROM users WHERE username=? COLLATE NOCASE
 AND deleted=0 AND suspended=0 AND join_nonce IS NULL AND mentions_enabled=1 AND id!=?`, name, authorID).Scan(&member.ID, &member.Role)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		readable, err := canReadTopic(ctx, tx, member, topicID)
		if err != nil {
			return err
		}
		if !readable {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mentions(post_id,user_id,topic_id,created_at) VALUES(?,?,?,?)
 ON CONFLICT DO NOTHING`, postID, member.ID, topicID, now); err != nil {
			return err
		}
	}
	return nil
}

// mention is one entry in a member's Mentions inbox.
type mention struct {
	Post   Post
	Unread bool
}

// mentionsQuery takes the reader, the reader ID, then the page limit and
// offset. CROSS JOIN keeps the member's mentions as the outer loop; left to
// itself SQLite walks every post newest first to match the order. Mentions in conversations the member can no longer read, and in
// removed posts, are left out at read time.
const mentionsQuery = visibleTopics + `, mention_page AS MATERIALIZED (
 SELECT m.post_id,m.read_at IS NULL AS unread FROM mentions m
 CROSS JOIN posts p ON p.id=m.post_id AND p.removed=0 JOIN visible_topics t ON t.id=m.topic_id
 WHERE m.user_id=? ORDER BY m.post_id DESC LIMIT ? OFFSET ?
)
SELECT p.id,p.topic_id,p.author_id,CASE WHEN u.deleted THEN 'Former member' ELSE u.username END,p.created_at,
 t.title,t.board_id,b.name,page.unread,
 (SELECT count(*) FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<=p.id)
FROM mention_page page CROSS JOIN posts p ON p.id=page.post_id JOIN users u ON u.id=p.author_id
JOIN visible_topics t ON t.id=p.topic_id JOIN visible_boards b ON b.id=t.board_id
ORDER BY page.post_id DESC`

func (s *Store) mentions(ctx context.Context, reader *User, limit, offset int) ([]mention, bool, error) {
	rows, err := s.db.QueryContext(ctx, mentionsQuery, append(readerArgs(reader), reader.ID, limit+1, offset)...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var out []mention
	for rows.Next() {
		var m mention
		p := &m.Post
		if err := rows.Scan(&p.ID, &p.TopicID, &p.AuthorID, &p.Author, &p.CreatedAt, &p.Topic.Title, &p.Topic.BoardID, &p.Topic.BoardName, &m.Unread, &p.Number); err != nil {
			return nil, false, err
		}
		p.Topic.ID = p.TopicID
		out = append(out, m)
	}
	return out[:min(len(out), limit)], len(out) > limit, rows.Err()
}

// unreadMentionsQuery takes the reader and the reader ID.
const unreadMentionsQuery = visibleTopics + `SELECT count(*) FROM mentions m
 JOIN posts p ON p.id=m.post_id AND p.removed=0 JOIN visible_topics t ON t.id=m.topic_id
 WHERE m.user_id=? AND m.read_at IS NULL`

func (s *Store) unreadMentions(ctx context.Context, reader *User) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, unreadMentionsQuery, append(readerArgs(reader), reader.ID)...).Scan(&n)
	return n, err
}

// markMentionsRead marks the reader's mentions in the given posts read, or
// every mention when posts is nil.
func (s *Store) markMentionsRead(ctx context.Context, reader *User, posts []int64) error {
	now := time.Now().Unix()
	if posts == nil {
		_, err := s.db.ExecContext(ctx, "UPDATE mentions SET read_at=? WHERE user_id=? AND read_at IS NULL", now, reader.ID)
		return err
	}
	if len(posts) == 0 {
		return nil
	}
	args := []any{now, reader.ID}
	for _, id := range posts {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, "UPDATE mentions SET read_at=? WHERE user_id=? AND read_at IS NULL AND post_id IN (?"+strings.Repeat(",?", len(posts)-1)+")", args...)
	return err
}

func (s *Store) mentionsEnabled(ctx context.Context, userID int64) (bool, error) {
	var enabled bool
	err := s.db.QueryRowContext(ctx, "SELECT mentions_enabled FROM users WHERE id=? AND deleted=0", userID).Scan(&enabled)
	return enabled, err
}

func (s *Store) setMentionsEnabled(ctx context.Context, userID int64, enabled bool) error {
	result, err := s.db.ExecContext(ctx, "UPDATE users SET mentions_enabled=? WHERE id=? AND deleted=0 AND suspended=0 AND join_nonce IS NULL", enabled, userID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, sql.ErrNoRows)
	}
	return nil
}

func (a *App) showMentions(w http.ResponseWriter, r *http.Request) {
	page, err := pageNumber(r)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "That page number is not valid.")
		return
	}
	reader := state(r).User
	mentions, more, err := a.store.mentions(r.Context(), reader, pageSize, (page-1)*pageSize)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	p := Page{View: "mentions", Title: "Mentions", Mentions: mentions}
	if p.MentionsOff, err = a.store.mentionsEnabled(r.Context(), reader.ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	p.MentionsOff = !p.MentionsOff
	if r.URL.Query().Get("saved") == "read" {
		p.Notice = "All mentions are marked as read."
	}
	pagination(r, &p, page, more)
	a.render(w, r, http.StatusOK, p)
}

func (a *App) readAllMentions(w http.ResponseWriter, r *http.Request) {
	if err := a.store.markMentionsRead(r.Context(), state(r).User, nil); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/recent/mentions?saved=read")
}

func (a *App) saveMentionPreference(w http.ResponseWriter, r *http.Request) {
	value := r.PostForm.Get("mentions")
	if len(r.PostForm["mentions"]) != 1 || value != "on" && value != "off" {
		a.fail(w, r, http.StatusBadRequest, "Choose whether to be told about mentions.")
		return
	}
	if err := a.store.setMentionsEnabled(r.Context(), state(r).User.ID, value == "on"); err != nil {
		a.storeError(w, r, err)
		return
	}
	a.redirect(w, r, "/account?saved=mentions#account-notifications")
}

// postIDs lists the IDs of the posts on a page.
func postIDs(posts []Post) []int64 {
	ids := make([]int64, 0, len(posts))
	for _, p := range posts {
		ids = append(ids, p.ID)
	}
	return ids
}
