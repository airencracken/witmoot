// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/airencracken/comfylib/apiscope"
	"github.com/airencracken/comfylib/token"
	"golang.org/x/crypto/bcrypt"
)

const (
	// apiKeyScheme prefixes Witmoot keys: wit_<prefix>_<secret>.
	apiKeyScheme = "wit"
	// apiKeyLimit caps how many keys one member holds.
	apiKeyLimit = 20
	// apiKeyNameLimit bounds a key's label.
	apiKeyNameLimit = 60
	// apiKeyTouch is how often last-used times are written, so reads do not
	// each cost a write.
	apiKeyTouch = time.Minute
	// apiPrefix is where every API route lives.
	apiPrefix = "/api/v1/"
)

// apiScopes is everything a Witmoot key can be allowed to do. Routes declare
// which scope they need; a route without one cannot be registered.
var apiScopes = apiscope.MustDeclare(apiscope.Scope{
	Name: "read", Label: "Read",
	Description: "See your unread replies and mentions, and search the conversations you can read, and list the ones people wrote in week by week, for titles, boards, dates and who wrote. Searching looks through what posts say but never shows it. Cannot post or change anything.",
})

// apiTerms is the current wording of what keys may do. Terms 1 covered only
// unread replies and mentions, so a key made under it reads nothing more until
// its owner connects again or makes a new one. Raise it whenever a route shows
// more than the wording before it said.
const apiTerms = 2

var (
	errAPIKeyName  = userError("Give the key a name of up to 60 characters, such as the device or widget that will use it.")
	errAPIKeyLimit = userError("You have 20 API keys. Revoke one you no longer use before creating another.")
	errKeyPace     = userError("Too many attempts. Wait a few minutes before trying again.")
	errKeyPassword = userError("Enter your current password to create an API key.")
)

// personalAPI says why a member who is not an owner can read nothing.
const personalAPI = "This forum is in Personal mode, so only its owners can read it."

var apiBearer = apiscope.Bearer{Shape: apiscope.Prefixed(apiKeyScheme)}

// apiKey is a key as the account page lists it.
type apiKey struct {
	ID     int64
	Name   string
	Scopes []apiscope.Scope
	// UnreadOnly marks a key made before keys could search.
	UnreadOnly bool
	// LastUsedAt is 0 for a key that has never been used.
	CreatedAt, LastUsedAt int64
}

func (s *Store) createAPIKey(ctx context.Context, userID int64, name string, now time.Time) (string, error) {
	name = strings.TrimSpace(name)
	if !validText(name, 1, apiKeyNameLimit) || strings.ContainsAny(name, "\r\n\t") {
		return "", errAPIKeyName
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	if err := requireActive(ctx, tx, userID); err != nil {
		return "", err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM api_keys WHERE user_id=?", userID).Scan(&count); err != nil {
		return "", err
	}
	if count >= apiKeyLimit {
		return "", errAPIKeyLimit
	}
	key := token.NewPrefixed(apiKeyScheme)
	// Every key is read-only today; the stored list is apiscope's canonical form.
	if _, err := tx.ExecContext(ctx, "INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at,terms) VALUES(?,?,?,?,?,?,?)",
		userID, name, key.Prefix, key.Hash, apiScopes.MustGrant("read").String(), now.Unix(), apiTerms); err != nil {
		return "", err
	}
	return key.Full, tx.Commit()
}

func (s *Store) apiKeys(ctx context.Context, userID int64) ([]apiKey, error) {
	return collect(ctx, s.db, "SELECT id,name,scopes,created_at,coalesce(last_used_at,0),terms<? FROM api_keys WHERE user_id=? ORDER BY id DESC", []any{apiTerms, userID},
		func(rows *sql.Rows) (k apiKey, err error) {
			var scopes string
			if err := rows.Scan(&k.ID, &k.Name, &scopes, &k.CreatedAt, &k.LastUsedAt, &k.UnreadOnly); err != nil {
				return k, err
			}
			if grant, err := apiScopes.Parse(scopes); err == nil {
				for _, name := range grant.Names() {
					scope, _ := apiScopes.Lookup(name)
					k.Scopes = append(k.Scopes, scope)
				}
			}
			return k, nil
		})
}

func (s *Store) apiKeyCount(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM api_keys WHERE user_id=?", userID).Scan(&n)
	return n, err
}

func (s *Store) revokeAPIKey(ctx context.Context, userID, keyID int64) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM api_keys WHERE id=? AND user_id=?", keyID, userID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// keyStamp changes whenever a member's keys are revoked together: by a password
// reset, or by suspending or deleting the account. It outlasts a suspension, so
// restoring the account does not bring an old approval back.
func (s *Store) keyStamp(ctx context.Context, userID int64) (string, error) {
	var hash string
	var suspensions int64
	err := s.db.QueryRowContext(ctx, "SELECT password_hash,suspension_revision FROM users WHERE id=?", userID).Scan(&hash, &suspensions)
	return token.Hash(fmt.Sprintf("%d:%s", suspensions, hash)), err
}

// endAPIKey deletes the key presented, whoever it belongs to. The whole key
// must match, not only its prefix; a key that does not exist is already ended.
func (s *Store) endAPIKey(ctx context.Context, presented string) error {
	prefix, ok := token.SplitPrefixed(apiKeyScheme, presented)
	if !ok {
		return nil
	}
	var id int64
	var hash string
	err := s.db.QueryRowContext(ctx, "SELECT id,key_hash FROM api_keys WHERE prefix=?", prefix).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !token.VerifyPrefixed(presented, hash) {
		return nil
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM api_keys WHERE id=?", id)
	return err
}

// apiKeyUser looks up a presented key, returning its owner, what it may do
// and the terms its owner approved. It reports sql.ErrNoRows for a key
// that does not exist, does not match, or belongs to a suspended or deleted
// account.
func (s *Store) apiKeyUser(ctx context.Context, presented string, now time.Time) (User, apiscope.Grant, int, error) {
	prefix, ok := token.SplitPrefixed(apiKeyScheme, presented)
	if !ok {
		return User{}, apiscope.Grant{}, 0, sql.ErrNoRows
	}
	var u User
	var keyID, lastUsed int64
	var terms int
	var hash, scopes string
	err := s.db.QueryRowContext(ctx, `SELECT k.id,k.key_hash,k.scopes,coalesce(k.last_used_at,0),u.id,u.username,u.role,u.timezone,k.terms
 FROM api_keys k JOIN users u ON u.id=k.user_id WHERE k.prefix=? AND u.suspended=0 AND u.deleted=0 AND u.join_nonce IS NULL`, prefix).
		Scan(&keyID, &hash, &scopes, &lastUsed, &u.ID, &u.Username, &u.Role, &u.Timezone, &terms)
	if err != nil {
		return User{}, apiscope.Grant{}, 0, err
	}
	if !token.VerifyPrefixed(presented, hash) {
		return User{}, apiscope.Grant{}, 0, sql.ErrNoRows
	}
	grant, err := apiScopes.Parse(scopes)
	if err != nil {
		// A row this release cannot read grants nothing.
		grant = apiScopes.None()
	}
	if now.Unix()-lastUsed >= int64(apiKeyTouch/time.Second) {
		if _, err := s.db.ExecContext(ctx, "UPDATE api_keys SET last_used_at=? WHERE id=?", now.Unix(), keyID); err != nil {
			return User{}, apiscope.Grant{}, 0, err
		}
	}
	return u, grant, terms, nil
}

type apiUserKey struct{}

// apiTermsKey holds the terms of the key a request presented.
type apiTermsKey struct{}

func apiUser(r *http.Request) *User {
	u, _ := r.Context().Value(apiUserKey{}).(*User)
	return u
}

// apiRoutes builds the scoped API router. Every route names its scope; a
// request for anything else under the prefix never reaches a handler.
func (a *App) apiRoutes() *apiscope.Router {
	api := &apiscope.Router{Set: apiScopes, Prefix: apiPrefix, Realm: "witmoot", Bearer: apiBearer, Refuse: writeAPIRefusal}
	api.HandleFunc("GET "+apiPrefix+"unread", "read", a.apiUnread)
	api.HandleFunc("GET "+apiPrefix+"search", "read", a.apiSearch)
	api.HandleFunc("GET "+apiPrefix+"shared", "read", a.apiShared)
	return api
}

// apiAuthenticate reads the bearer key and records who it belongs to and
// what it may do. Sessions never authenticate API requests.
func (a *App) apiAuthenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented, err := apiBearer.Token(r)
		if err == nil {
			user, grant, terms, err := a.store.apiKeyUser(r.Context(), presented, a.clock())
			switch {
			case err == nil:
				ctx := context.WithValue(apiscope.WithGrant(r.Context(), grant), apiTermsKey{}, terms)
				r = r.WithContext(context.WithValue(ctx, apiUserKey{}, &user))
			case !errors.Is(err, sql.ErrNoRows):
				slog.Error("look up API key", "error", err)
				writeAPIJSON(w, http.StatusInternalServerError, apiError{Error: "server_error", Message: "Something went wrong. Try again later."})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type apiError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeAPIRefusal(w http.ResponseWriter, _ *http.Request, refusal apiscope.Refusal) {
	code := refusal.Code
	if code == "" {
		code = "unauthorized"
	}
	writeAPIJSON(w, refusal.Status, apiError{Error: code, Message: refusal.Message})
}

func writeAPIJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("API response interrupted", "error", err)
	}
}

// apiUnreadResponse is GET /api/v1/unread. It carries titles, board names
// and counts, never post text.
type apiUnreadResponse struct {
	Page     int                `json:"page"`
	NextPage *int               `json:"next_page"`
	Counts   apiUnreadCounts    `json:"counts"`
	Replies  []apiUnreadReply   `json:"replies"`
	Mentions []apiUnreadMention `json:"mentions"`
}

type apiUnreadCounts struct {
	Conversations int `json:"conversations"`
	Replies       int `json:"replies"`
	Mentions      int `json:"mentions"`
}

type apiUnreadReply struct {
	ConversationID int64  `json:"conversation_id"`
	Title          string `json:"title"`
	BoardID        int64  `json:"board_id"`
	Board          string `json:"board"`
	Unread         int    `json:"unread"`
	URL            string `json:"url"`
}

type apiUnreadMention struct {
	PostID         int64  `json:"post_id"`
	ConversationID int64  `json:"conversation_id"`
	Title          string `json:"title"`
	BoardID        int64  `json:"board_id"`
	Board          string `json:"board"`
	Author         string `json:"author"`
	CreatedAt      string `json:"created_at"`
	URL            string `json:"url"`
}

// unreadMentionListQuery takes the reader, the reader ID, then the page
// limit and offset. It lists only unread mentions.
const unreadMentionListQuery = visibleTopics + `, mention_page AS MATERIALIZED (
 SELECT m.post_id FROM mentions m
 CROSS JOIN posts p ON p.id=m.post_id AND p.removed=0 JOIN visible_topics t ON t.id=m.topic_id
 WHERE m.user_id=? AND m.read_at IS NULL ORDER BY m.post_id DESC LIMIT ? OFFSET ?
)
SELECT p.id,p.topic_id,CASE WHEN u.deleted THEN 'Former member' ELSE u.username END,p.created_at,t.title,t.board_id,b.name,
 (SELECT count(*) FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<=p.id)
FROM mention_page page CROSS JOIN posts p ON p.id=page.post_id JOIN users u ON u.id=p.author_id
JOIN visible_topics t ON t.id=p.topic_id JOIN visible_boards b ON b.id=t.board_id
ORDER BY page.post_id DESC`

func (s *Store) unreadMentionList(ctx context.Context, reader *User, limit, offset int) ([]Post, bool, error) {
	posts, err := collect(ctx, s.db, unreadMentionListQuery, append(readerArgs(reader), reader.ID, limit+1, offset), func(rows *sql.Rows) (p Post, err error) {
		return p, rows.Scan(&p.ID, &p.TopicID, &p.Author, &p.CreatedAt, &p.Topic.Title, &p.Topic.BoardID, &p.Topic.BoardName, &p.Number)
	})
	return posts[:min(len(posts), limit)], len(posts) > limit, err
}

// apiCanRead refuses members of a forum in Personal mode who are not owners.
func (a *App) apiCanRead(w http.ResponseWriter, r *http.Request, user *User) bool {
	mode, err := readMode(r.Context(), a.store.db)
	if err != nil {
		a.apiServerError(w, err)
		return false
	}
	if !(requestState{User: user, Mode: mode}).canRead() {
		writeAPIJSON(w, http.StatusForbidden, apiError{Error: "forbidden", Message: personalAPI})
		return false
	}
	return true
}

func (a *App) apiUnread(w http.ResponseWriter, r *http.Request) {
	user := apiUser(r)
	if len(r.URL.Query()["page"]) > 1 {
		writeAPIJSON(w, http.StatusBadRequest, apiError{Error: "invalid_request", Message: "Send page once."})
		return
	}
	page, err := pageNumber(r)
	if err != nil {
		writeAPIJSON(w, http.StatusBadRequest, apiError{Error: "invalid_request", Message: "page must be a whole number from 1 to 10000."})
		return
	}
	if !a.apiCanRead(w, r, user) {
		return
	}
	ctx, offset := r.Context(), (page-1)*pageSize
	conversations, moreReplies, err := a.store.unreadConversations(ctx, user, pageSize, offset)
	if err != nil {
		a.apiServerError(w, err)
		return
	}
	mentions, moreMentions, err := a.store.unreadMentionList(ctx, user, pageSize, offset)
	if err != nil {
		a.apiServerError(w, err)
		return
	}
	response := apiUnreadResponse{Page: page, Replies: []apiUnreadReply{}, Mentions: []apiUnreadMention{}}
	if response.Counts.Conversations, response.Counts.Replies, err = a.store.unreadTotals(ctx, user); err != nil {
		a.apiServerError(w, err)
		return
	}
	if response.Counts.Mentions, err = a.store.unreadMentions(ctx, user); err != nil {
		a.apiServerError(w, err)
		return
	}
	if moreReplies || moreMentions {
		next := page + 1
		response.NextPage = &next
	}
	base := a.origin(r)
	for _, c := range conversations {
		response.Replies = append(response.Replies, apiUnreadReply{
			ConversationID: c.First.TopicID, Title: c.First.Topic.Title, BoardID: c.First.Topic.BoardID, Board: c.First.Topic.BoardName,
			Unread: c.Count, URL: base + c.First.URL(),
		})
	}
	for _, p := range mentions {
		response.Mentions = append(response.Mentions, apiUnreadMention{
			PostID: p.ID, ConversationID: p.TopicID, Title: p.Topic.Title, BoardID: p.Topic.BoardID, Board: p.Topic.BoardName,
			Author: p.Author, CreatedAt: time.Unix(p.CreatedAt, 0).UTC().Format(time.RFC3339), URL: base + p.URL(),
		})
	}
	writeAPIJSON(w, http.StatusOK, response)
}

func (a *App) apiServerError(w http.ResponseWriter, err error) {
	slog.Error("API request", "error", err)
	writeAPIJSON(w, http.StatusInternalServerError, apiError{Error: "server_error", Message: "Something went wrong. Try again later."})
}

// confirmKeyPassword is the rule for making a key, from the account page or
// by connecting Overlook. A key outlives the session that made it, so it asks
// for the password again, with the same pacing as signing in.
func (a *App) confirmKeyPassword(ctx context.Context, userID int64, username, password string) error {
	limit := fmt.Sprintf("api-key:%d", userID)
	if !a.limiter.allow(limit) {
		return errKeyPace
	}
	_, hash, err := a.store.Credentials(ctx, username)
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return errKeyPassword
	}
	a.limiter.refund(limit)
	return nil
}

// createAPIKeyHandler shows the new key once, on the page itself, so it never
// travels in a URL or a redirect. Every response is already no-store.
func (a *App) createAPIKeyHandler(w http.ResponseWriter, r *http.Request) {
	user := state(r).User
	if len(r.PostForm["name"]) > 1 || len(r.PostForm["current_password"]) > 1 {
		a.fail(w, r, http.StatusBadRequest, "Send each field once.")
		return
	}
	refuse := func(status int, err error) {
		a.render(w, r, status, a.accountPage(r, err.Error(), "", user.Email))
	}
	err := a.confirmKeyPassword(r.Context(), user.ID, user.Username, r.PostForm.Get("current_password"))
	switch {
	case errors.Is(err, errKeyPace):
		refuse(http.StatusTooManyRequests, err)
		return
	case errors.Is(err, errKeyPassword):
		refuse(http.StatusForbidden, err)
		return
	case err != nil:
		a.serverError(w, r, err)
		return
	}
	key, err := a.store.createAPIKey(r.Context(), user.ID, r.PostForm.Get("name"), a.clock())
	if errors.Is(err, errAPIKeyName) || errors.Is(err, errAPIKeyLimit) {
		refuse(http.StatusUnprocessableEntity, err)
		return
	}
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	page := a.accountPage(r, "", "", user.Email)
	page.NewAPIKey = key
	a.render(w, r, http.StatusOK, page)
}

func (a *App) revokeAPIKeyHandler(w http.ResponseWriter, r *http.Request) {
	err := a.store.revokeAPIKey(r.Context(), state(r).User.ID, pathID(r))
	if errors.Is(err, sql.ErrNoRows) {
		a.fail(w, r, http.StatusNotFound, "That key does not exist or was already revoked.")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/account?saved=key-revoked#account-api-keys")
}
