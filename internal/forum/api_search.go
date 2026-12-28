// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	apiSearchDefault = 10
	apiSearchMax     = 20
)

// apiSearchItem has the same shape in every Comfyware app that serves
// GET /api/v1/search, and carries IDs, not addresses. Witmoot leaves out text:
// its API never returns what posts say, and neither does its search page.
type apiSearchItem struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
	Page int64  `json:"page_id"`
	// From started the conversation, and Group is its board.
	From  string `json:"from"`
	About string `json:"about"`
	Group string `json:"group"`
	// At is the latest reply, which is what the list is ordered by.
	At time.Time `json:"at"`
}

type apiSearchResponse struct {
	Items []apiSearchItem `json:"items"`
	More  bool            `json:"more"`
}

func apiSearchParameters(raw string) (query string, limit int, ok bool) {
	values, err := url.ParseQuery(raw)
	if err != nil || len(values["q"]) != 1 {
		return "", 0, false
	}
	query, limit = strings.TrimSpace(values.Get("q")), apiSearchDefault
	if query == "" || !utf8.ValidString(query) || utf8.RuneCountInString(query) > searchLength || strings.ContainsFunc(query, unicode.IsControl) {
		return "", 0, false
	}
	if given := values["limit"]; len(given) > 0 {
		limit, err = strconv.Atoi(given[0])
		if err != nil || len(given) != 1 || limit < 1 || limit > apiSearchMax || strconv.Itoa(limit) != given[0] {
			return "", 0, false
		}
	}
	values.Del("q")
	values.Del("limit")
	return query, limit, len(values) == 0
}

// apiSearch finds the conversations the key's owner would find on the search
// page, latest activity first. What was asked is never logged.
func (a *App) apiSearch(w http.ResponseWriter, r *http.Request) {
	query, limit, ok := apiSearchParameters(r.URL.RawQuery)
	if !ok {
		writeAPIJSON(w, http.StatusBadRequest, apiError{Error: "invalid_request", Message: "q must be 1 to 100 characters, sent once, with nothing else but a limit from 1 to 20."})
		return
	}
	user, ok := a.apiApproved(w, r)
	if !ok {
		return
	}
	topics, more, err := a.store.Topics(r.Context(), 0, query, limit, 0, user)
	if err != nil {
		a.apiServerError(w, err)
		return
	}
	response := apiSearchResponse{Items: []apiSearchItem{}, More: more}
	for _, t := range topics {
		response.Items = append(response.Items, apiSearchItem{Kind: "conversation", ID: t.ID, Page: t.ID, From: t.Author,
			About: t.Title, Group: t.BoardName, At: time.Unix(t.UpdatedAt, 0).UTC()})
	}
	writeAPIJSON(w, http.StatusOK, response)
}

// apiApproved is the key's owner, if they approved more than their unread
// list and can read the forum now. Otherwise it answers the request.
func (a *App) apiApproved(w http.ResponseWriter, r *http.Request) (*User, bool) {
	if terms, _ := r.Context().Value(apiTermsKey{}).(int); terms < apiTerms {
		writeAPIJSON(w, http.StatusForbidden, apiError{Error: "approval_needed", Message: "This key was made when keys could read only unread replies and mentions. Connect again, or create a new key, to allow this."})
		return nil, false
	}
	user := apiUser(r)
	return user, a.apiCanRead(w, r, user)
}
