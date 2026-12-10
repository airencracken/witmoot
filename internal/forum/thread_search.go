// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// threadMatchesQuery takes the reader, the search text, the conversation,
// then the page limit and offset.
const threadMatchesQuery = visibleTopics + `, matches AS MATERIALIZED (
 SELECT p.id,p.topic_id,p.author_id,p.created_at,p.body,instr(lower(p.body),lower(?)) AS found
 FROM posts p JOIN visible_topics t ON t.id=p.topic_id
 WHERE p.topic_id=? AND p.removed=0 AND found>0 ORDER BY p.id LIMIT ? OFFSET ?
)
SELECT p.id,p.topic_id,CASE WHEN u.deleted THEN 'Former member' ELSE u.username END,p.created_at,
 CASE WHEN found>61 THEN '…' ELSE '' END || substr(p.body,max(1,found-60),220) ||
 CASE WHEN length(p.body)>max(1,found-60)+219 THEN '…' ELSE '' END,
 (SELECT count(*) FROM posts prior WHERE prior.topic_id=p.topic_id AND prior.id<=p.id)
FROM matches p JOIN users u ON u.id=p.author_id ORDER BY p.id`

func (s *Store) threadMatches(ctx context.Context, reader *User, topicID int64, query string, limit, offset int) ([]Post, bool, error) {
	rows, err := s.db.QueryContext(ctx, threadMatchesQuery, append(readerArgs(reader), query, topicID, limit+1, offset)...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var posts []Post
	for rows.Next() {
		var p Post
		if err := rows.Scan(&p.ID, &p.TopicID, &p.Author, &p.CreatedAt, &p.Body, &p.Number); err != nil {
			return nil, false, err
		}
		posts = append(posts, p)
	}
	return posts[:min(len(posts), limit)], len(posts) > limit, rows.Err()
}

func (a *App) searchThread(w http.ResponseWriter, r *http.Request) {
	reader := state(r).User
	topic, err := a.store.Topic(r.Context(), pathID(r), reader)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	page, pageErr := pageNumber(r)
	query := strings.TrimSpace(values.Get("q"))
	if err != nil || pageErr != nil || len(values["q"]) > 1 || len(values["page"]) > 1 ||
		!utf8.ValidString(query) || utf8.RuneCountInString(query) > 100 || strings.ContainsFunc(query, unicode.IsControl) {
		a.fail(w, r, http.StatusBadRequest, "Enter a search of up to 100 characters and a valid page.")
		return
	}
	p := Page{View: "thread-search", Title: "Find in conversation", Topic: topic, Query: query}
	if query != "" {
		posts, more, err := a.store.threadMatches(r.Context(), reader, topic.ID, query, pageSize, (page-1)*pageSize)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		p.Posts = posts
		pagination(r, &p, page, more)
	}
	a.render(w, r, http.StatusOK, p)
}
