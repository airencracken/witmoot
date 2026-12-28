// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

const (
	sharedMax = 20
	// sharedSpan leaves room for a week in which the clocks change.
	sharedSpan = 8 * 24 * time.Hour
	// sharedPeople is how many of the people who wrote are named.
	sharedPeople = 12
)

// apiSharedItem is one conversation in GET /api/v1/shared. Comfyware apps that
// serve this route share its shape, and it carries IDs, not addresses. Like
// the rest of Witmoot's API it never says what posts say.
type apiSharedItem struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
	Page int64  `json:"page_id"`
	// From started the conversation, and Group is its board.
	From  string `json:"from"`
	About string `json:"about"`
	Group string `json:"group"`
	// People wrote in it during the time asked about.
	People []string `json:"people"`
	// Started says the conversation began during that time.
	Started bool `json:"started"`
	// At is the latest post during that time.
	At time.Time `json:"at"`
}

type apiSharedResponse struct {
	Items []apiSharedItem `json:"items"`
	More  bool            `json:"more"`
}

// sharedWindow reads which stretch of time to look at. The caller names both ends,
// so what a week is stays its business.
func sharedWindow(raw string) (from, until time.Time, limit int, ok bool) {
	values, err := url.ParseQuery(raw)
	if err != nil || len(values["from"]) != 1 || len(values["until"]) != 1 || len(values["limit"]) > 1 {
		return from, until, 0, false
	}
	from, fromErr := time.Parse(time.RFC3339, values.Get("from"))
	until, untilErr := time.Parse(time.RFC3339, values.Get("until"))
	limit = sharedMax
	if values.Has("limit") {
		limit, err = strconv.Atoi(values.Get("limit"))
		if err != nil || limit < 1 || limit > sharedMax || strconv.Itoa(limit) != values.Get("limit") {
			return from, until, 0, false
		}
	}
	values.Del("from")
	values.Del("until")
	values.Del("limit")
	ok = errors.Join(fromErr, untilErr) == nil && len(values) == 0 && from.Year() >= 2000 && until.Year() < 10000 &&
		until.After(from) && until.Sub(from) <= sharedSpan
	return from, until, limit, ok
}

// sharedQuery takes the reader, then the two ends of the time and the limit.
// CROSS JOIN starts from the time's posts rather than every conversation.
// Boards an owner archived are left out, as on the list of conversations.
const sharedQuery = visibleTopics + `SELECT t.id, t.title, CASE WHEN u.deleted THEN 'Former member' ELSE u.username END, b.name, t.created_at, max(p.created_at),
	json_group_array(DISTINCT CASE WHEN w.deleted THEN 'Former member' ELSE w.username END)
	FROM posts p INDEXED BY posts_recent CROSS JOIN visible_topics t ON t.id = p.topic_id JOIN visible_boards b ON b.id = t.board_id
	JOIN users u ON u.id = t.author_id JOIN users w ON w.id = p.author_id
	WHERE p.removed = 0 AND p.created_at >= ? AND p.created_at < ? AND b.archived = 0
	GROUP BY t.id ORDER BY max(p.created_at) DESC, t.id DESC LIMIT ?`

// sharedBetween lists the conversations people wrote in from from up to until,
// within what reader can read now.
func (s *Store) sharedBetween(ctx context.Context, reader *User, from, until time.Time, limit int) ([]apiSharedItem, error) {
	rows, err := s.db.QueryContext(ctx, sharedQuery, append(readerArgs(reader), from.Unix(), until.Unix(), limit)...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	items := []apiSharedItem{}
	for rows.Next() {
		item := apiSharedItem{Kind: "conversation"}
		var started, last int64
		var people string
		if err := rows.Scan(&item.ID, &item.About, &item.From, &item.Group, &started, &last, &people); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(people), &item.People); err != nil {
			return nil, err
		}
		slices.Sort(item.People)
		item.People = item.People[:min(sharedPeople, len(item.People))]
		item.Page, item.Started, item.At = item.ID, started >= from.Unix(), time.Unix(last, 0).UTC()
		items = append(items, item)
	}
	return items, rows.Err()
}

// apiShared lists the conversations people wrote in during a stretch of time,
// for Overlook's Sunday paper. It marks nothing as read.
func (a *App) apiShared(w http.ResponseWriter, r *http.Request) {
	from, until, limit, ok := sharedWindow(r.URL.RawQuery)
	if !ok {
		writeAPIJSON(w, http.StatusBadRequest, apiError{Error: "invalid_request", Message: "Give from and until as times such as 2026-12-20T08:00:00Z, at most 8 days apart, and optionally a limit from 1 to 20."})
		return
	}
	user, ok := a.apiApproved(w, r)
	if !ok {
		return
	}
	items, err := a.store.sharedBetween(r.Context(), user, from, until, limit+1)
	if err != nil {
		a.apiServerError(w, err)
		return
	}
	writeAPIJSON(w, http.StatusOK, apiSharedResponse{Items: items[:min(limit, len(items))], More: len(items) > limit})
}
