// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"net/http"
)

// unreadMarks finds where the reader stopped in each conversation; it takes
// the reader ID twice.
const unreadMarks = `, reading_marks AS (
 SELECT topic_id,post_id FROM reading_progress WHERE user_id=?
 UNION ALL
 SELECT topic_id,post_id FROM reading_bookmarks WHERE user_id=?
), positions AS (
 SELECT topic_id,max(post_id) AS post_id FROM reading_marks GROUP BY topic_id
)`

// unreadGroups is one row per conversation with replies after the reader's
// mark; it takes the reader ID, so their own posts do not count.
const unreadGroups = `
 SELECT t.id AS topic_id,min(p.id) AS first_id,max(p.id) AS last_id,count(*) AS replies
 FROM positions pos JOIN visible_topics t ON t.id=pos.topic_id
 JOIN visible_boards b ON b.id=t.board_id JOIN posts p ON p.topic_id=t.id
 WHERE b.archived=0 AND p.id>pos.post_id AND p.removed=0 AND p.author_id<>?
 GROUP BY t.id`

// unreadQuery takes the reader, the reader ID three times, then the page
// limit and offset.
const unreadQuery = visibleTopics + unreadMarks + `, unread_page AS MATERIALIZED (` + unreadGroups + ` ORDER BY last_id DESC LIMIT ? OFFSET ?
)
SELECT unread.topic_id,t.title,t.board_id,b.name,unread.first_id,unread.replies,
 (SELECT count(*) FROM posts prior WHERE prior.topic_id=t.id AND prior.id<=unread.first_id)
FROM unread_page unread JOIN visible_topics t ON t.id=unread.topic_id JOIN visible_boards b ON b.id=t.board_id
ORDER BY unread.last_id DESC`

// unreadTotalsQuery counts the conversations and replies unreadQuery pages
// through; it takes the reader and the reader ID three times.
const unreadTotalsQuery = visibleTopics + unreadMarks + `
SELECT count(*),coalesce(sum(replies),0) FROM (` + unreadGroups + `)`

func (s *Store) unreadTotals(ctx context.Context, reader *User) (conversations, replies int, err error) {
	err = s.db.QueryRowContext(ctx, unreadTotalsQuery, append(readerArgs(reader), reader.ID, reader.ID, reader.ID)...).Scan(&conversations, &replies)
	return conversations, replies, err
}

type unreadConversation struct {
	First Post
	Count int
}

func (s *Store) unreadConversations(ctx context.Context, reader *User, limit, offset int) ([]unreadConversation, bool, error) {
	rows, err := s.db.QueryContext(ctx, unreadQuery, append(readerArgs(reader), reader.ID, reader.ID, reader.ID, limit+1, offset)...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var conversations []unreadConversation
	for rows.Next() {
		var conversation unreadConversation
		p := &conversation.First
		if err := rows.Scan(&p.TopicID, &p.Topic.Title, &p.Topic.BoardID, &p.Topic.BoardName,
			&p.ID, &conversation.Count, &p.Number); err != nil {
			return nil, false, err
		}
		conversations = append(conversations, conversation)
	}
	return conversations[:min(len(conversations), limit)], len(conversations) > limit, rows.Err()
}

func (a *App) unreadReplies(w http.ResponseWriter, r *http.Request) {
	page, err := pageNumber(r)
	if err != nil {
		a.fail(w, r, http.StatusBadRequest, "That page number is not valid.")
		return
	}
	conversations, more, err := a.store.unreadConversations(r.Context(), state(r).User, pageSize, (page-1)*pageSize)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	p := Page{View: "unread", Title: "Unread replies", Unread: conversations}
	pagination(r, &p, page, more)
	a.render(w, r, http.StatusOK, p)
}
