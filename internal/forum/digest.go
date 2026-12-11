// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/airencracken/comfylib/smtp"
)

const (
	// digestItems caps each section of a digest; the rest are counted.
	digestItems = 10
	// digestPollWindow is how far ahead "closing soon" looks.
	digestPollWindow = 7 * 24 * time.Hour
	// digestWindow is the longest stretch one digest covers.
	digestWindow = 7 * 24 * time.Hour
)

var errDigestSchedule = userError("Choose a day of the week and an hour for your digest.")

// digestSchedule is a member's choice of when, if ever, to get a digest.
type digestSchedule struct {
	Enabled   bool
	Day, Hour int
}

// DayName names the chosen weekday.
func (d digestSchedule) DayName() string { return digestDays[d.Day-1] }

var digestDays = [7]string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

// DigestDays lists the weekdays with their ISO numbers, for the form.
func (Page) DigestDays() []struct {
	Number int
	Name   string
} {
	days := make([]struct {
		Number int
		Name   string
	}, len(digestDays))
	for i, name := range digestDays {
		days[i].Number, days[i].Name = i+1, name
	}
	return days
}

// DigestHours lists the hours of the day as 24-hour clock labels.
func (Page) DigestHours() []string {
	hours := make([]string, 24)
	for i := range hours {
		hours[i] = fmt.Sprintf("%02d:00", i)
	}
	return hours
}

func (s *Store) digestSchedule(ctx context.Context, userID int64) (digestSchedule, error) {
	var d digestSchedule
	err := s.db.QueryRowContext(ctx, "SELECT digest_enabled, digest_day, digest_hour FROM users WHERE id=? AND deleted=0", userID).Scan(&d.Enabled, &d.Day, &d.Hour)
	return d, err
}

// setDigestSchedule saves a member's choice. Saving starts the schedule
// afresh: a slot already past this week is not sent until next week.
func (s *Store) setDigestSchedule(ctx context.Context, userID int64, d digestSchedule, now time.Time) error {
	if d.Day < 1 || d.Day > 7 || d.Hour < 0 || d.Hour > 23 {
		return errDigestSchedule
	}
	result, err := s.db.ExecContext(ctx, "UPDATE users SET digest_enabled=?, digest_day=?, digest_hour=?, digest_since=? WHERE id=? AND deleted=0 AND suspended=0 AND join_nonce IS NULL",
		d.Enabled, d.Day, d.Hour, now.Unix(), userID)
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

// digestSlot returns when this week's digest is due for a member and the
// ISO week it belongs to, in their time zone.
func digestSlot(now time.Time, location *time.Location, day, hour int) (time.Time, string) {
	local := now.In(location)
	weekday := int(local.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	slot := time.Date(local.Year(), local.Month(), local.Day()-weekday+day, hour, 0, 0, 0, location)
	year, week := slot.ISOWeek()
	return slot, fmt.Sprintf("%04d-W%02d", year, week)
}

// digestRecipient is a member with digests on, as read at send time.
type digestRecipient struct {
	User
	Email           string
	Day, Hour       int
	Since, LastSent int64
}

func (s *Store) digestRecipients(ctx context.Context) ([]digestRecipient, error) {
	return collect(ctx, s.db, `SELECT u.id,u.username,u.role,u.email,u.timezone,u.digest_day,u.digest_hour,u.digest_since,
 coalesce((SELECT max(claimed_at) FROM digest_sends d WHERE d.user_id=u.id AND d.items IS NOT NULL),0)
 FROM users u WHERE u.digest_enabled=1 AND u.suspended=0 AND u.deleted=0 AND u.join_nonce IS NULL AND u.email<>'' AND u.confirmed_email=u.email ORDER BY u.id`, nil,
		func(rows *sql.Rows) (r digestRecipient, err error) {
			return r, rows.Scan(&r.ID, &r.Username, &r.Role, &r.Email, &r.Timezone, &r.Day, &r.Hour, &r.Since, &r.LastSent)
		})
}

// claimDigest records that a member's digest for a week is being sent. Only
// the first claim succeeds, which keeps a week to one email.
func (s *Store) claimDigest(ctx context.Context, userID int64, week string, now time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO digest_sends(user_id,week,claimed_at) SELECT ?,?,?
 WHERE EXISTS (SELECT 1 FROM users WHERE id=? AND digest_enabled=1 AND suspended=0 AND deleted=0 AND join_nonce IS NULL AND email<>'' AND confirmed_email=email) ON CONFLICT DO NOTHING`, userID, week, now.Unix(), userID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) finishDigest(ctx context.Context, userID int64, week string, items int) error {
	_, err := s.db.ExecContext(ctx, "UPDATE digest_sends SET items=? WHERE user_id=? AND week=?", items, userID, week)
	return err
}

// releaseDigest gives up a claim after a failed send, so a later run retries.
func (s *Store) releaseDigest(ctx context.Context, userID int64, week string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM digest_sends WHERE user_id=? AND week=? AND items IS NULL", userID, week)
	return err
}

// digestEntry is one line of a digest.
type digestEntry struct {
	TopicID, PostID      int64
	Title, Board, Author string
	Number, Count        int
	At                   int64
	Question             string
	Voted                bool
}

func (e digestEntry) link(base string) string {
	if e.PostID != 0 {
		return base + Post{ID: e.PostID, TopicID: e.TopicID, Number: e.Number}.URL()
	}
	return fmt.Sprintf("%s/topics/%d", base, e.TopicID)
}

type digestSection struct {
	Entries []digestEntry
	Total   int
}

// digestContent is what one member may read that happened in a window.
type digestContent struct {
	Mentions, Started, Replies, Polls digestSection
}

func (c digestContent) items() int {
	return c.Mentions.Total + c.Started.Total + c.Replies.Total + c.Polls.Total
}

const digestMentionsQuery = visibleTopics + `
SELECT t.id,p.id,t.title,b.name,u.username,(SELECT count(*) FROM posts prior WHERE prior.topic_id=t.id AND prior.id<=p.id),0,m.created_at,'',0,count(*) OVER ()
FROM mentions m CROSS JOIN posts p ON p.id=m.post_id AND p.removed=0 JOIN visible_topics t ON t.id=m.topic_id
JOIN visible_boards b ON b.id=t.board_id JOIN users u ON u.id=p.author_id
WHERE m.user_id=? AND m.read_at IS NULL AND m.created_at>? AND m.created_at<=? AND b.archived=0
ORDER BY m.post_id DESC LIMIT ?`

const digestStartedQuery = visibleTopics + `
SELECT t.id,0,t.title,b.name,u.username,1,0,t.created_at,'',0,count(*) OVER ()
FROM visible_topics t JOIN visible_boards b ON b.id=t.board_id JOIN users u ON u.id=t.author_id
WHERE t.created_at>? AND t.created_at<=? AND t.author_id<>? AND b.archived=0
 AND (SELECT opening.removed FROM posts opening WHERE opening.topic_id=t.id ORDER BY opening.id LIMIT 1)=0
ORDER BY t.created_at DESC,t.id DESC LIMIT ?`

const digestRepliesQuery = visibleTopics + `, replies AS MATERIALIZED (
 SELECT p.topic_id,min(p.id) AS first_id,max(p.id) AS last_id,count(*) AS replies FROM posts p
 WHERE p.created_at>? AND p.created_at<=? AND p.removed=0 AND p.author_id<>?
 AND EXISTS (SELECT 1 FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<p.id)
 GROUP BY p.topic_id
)
SELECT t.id,r.first_id,t.title,b.name,'',(SELECT count(*) FROM posts prior WHERE prior.topic_id=t.id AND prior.id<=r.first_id),r.replies,0,'',0,count(*) OVER ()
FROM replies r JOIN visible_topics t ON t.id=r.topic_id JOIN visible_boards b ON b.id=t.board_id
WHERE b.archived=0 ORDER BY r.last_id DESC LIMIT ?`

const digestPollsQuery = visibleTopics + `
SELECT t.id,0,t.title,b.name,'',1,0,tp.closes_at,tp.question,EXISTS (SELECT 1 FROM poll_votes v WHERE v.topic_id=tp.topic_id AND v.user_id=?),count(*) OVER ()
FROM topic_polls tp JOIN visible_topics t ON t.id=tp.topic_id JOIN visible_boards b ON b.id=t.board_id
WHERE tp.closed=0 AND tp.closes_at>? AND tp.closes_at<=? AND b.archived=0
ORDER BY tp.closes_at,t.id LIMIT ?`

// digestFor gathers a member's digest for the window (from, to], checking
// what they may read now rather than when the posts were written.
func (s *Store) digestFor(ctx context.Context, user *User, from, to time.Time) (digestContent, error) {
	var c digestContent
	mode, err := readMode(ctx, s.db)
	if err != nil || !(requestState{User: user, Mode: mode}).canRead() {
		return c, err
	}
	reader := readerArgs(user)
	for _, q := range []struct {
		section *digestSection
		query   string
		args    []any
	}{
		{&c.Mentions, digestMentionsQuery, []any{user.ID, from.Unix(), to.Unix(), digestItems}},
		{&c.Started, digestStartedQuery, []any{from.Unix(), to.Unix(), user.ID, digestItems}},
		{&c.Replies, digestRepliesQuery, []any{from.Unix(), to.Unix(), user.ID, digestItems}},
		{&c.Polls, digestPollsQuery, []any{user.ID, to.Unix(), to.Add(digestPollWindow).Unix(), digestItems}},
	} {
		entries, err := collect(ctx, s.db, q.query, append(append([]any{}, reader...), q.args...), func(rows *sql.Rows) (e digestEntry, err error) {
			return e, rows.Scan(&e.TopicID, &e.PostID, &e.Title, &e.Board, &e.Author, &e.Number, &e.Count, &e.At, &e.Question, &e.Voted, &q.section.Total)
		})
		if err != nil {
			return c, err
		}
		q.section.Entries = entries
	}
	return c, nil
}

// digestKey reads the key that signs unsubscribe links.
func (s *Store) digestKey(ctx context.Context) ([]byte, error) {
	var key string
	if err := s.db.QueryRowContext(ctx, "SELECT digest_key FROM settings WHERE id=1").Scan(&key); err != nil {
		return nil, err
	}
	decoded, err := hex.DecodeString(key)
	if err != nil || len(decoded) != 32 {
		return nil, errors.New("the digest signing key is missing")
	}
	return decoded, nil
}

func unsubscribeToken(key []byte, userID int64) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("witmoot digest unsubscribe\x00" + strconv.FormatInt(userID, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

func validUnsubscribe(key []byte, userID int64, token string) bool {
	return userID > 0 && hmac.Equal([]byte(unsubscribeToken(key, userID)), []byte(token))
}

// digestAvailable reports whether digests can be sent: they need a mail
// relay, and the public address for links.
func (a *App) digestAvailable() bool { return a.mailer.Enabled() && a.config.BaseURL != "" }

func (a *App) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// SendDigests sends each member's weekly digest once it is due. It is safe
// to run as often as wanted, and from more than one process: each week's
// digest is claimed before it is sent.
func (a *App) SendDigests(ctx context.Context) error {
	if !a.digestAvailable() {
		return nil
	}
	recipients, err := a.store.digestRecipients(ctx)
	if err != nil {
		return err
	}
	var key []byte
	site := ""
	var failures []error
	for _, r := range recipients {
		now := a.clock()
		location := displayTimezone(r.Timezone)
		slot, week := digestSlot(now, location, r.Day, r.Hour)
		if now.Before(slot) || slot.Unix() < r.Since {
			continue
		}
		claimed, err := a.store.claimDigest(ctx, r.ID, week, now)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		from := now.Add(-digestWindow)
		if last := time.Unix(r.LastSent, 0); r.LastSent > 0 && last.After(from) {
			from = last
		}
		content, err := a.store.digestFor(ctx, &r.User, from, now)
		if err != nil {
			return errors.Join(err, a.store.releaseDigest(ctx, r.ID, week))
		}
		if content.items() == 0 {
			// Nothing to say is not worth an email; the week is still done.
			if err := a.store.finishDigest(ctx, r.ID, week, 0); err != nil {
				return err
			}
			continue
		}
		if key == nil {
			if key, err = a.store.digestKey(ctx); err != nil {
				return errors.Join(err, a.store.releaseDigest(ctx, r.ID, week))
			}
			site = a.siteNameFor(ctx)
		}
		message := digestMessage(r, site, a.config.BaseURL, unsubscribeToken(key, r.ID), Page{timezone: location}, from, content)
		if err := a.mailer.Send(ctx, message); err != nil {
			slog.Error("send weekly digest", "user", r.ID, "error", err)
			failures = append(failures, err, a.store.releaseDigest(ctx, r.ID, week))
			continue
		}
		if err := a.store.finishDigest(ctx, r.ID, week, content.items()); err != nil {
			return err
		}
		slog.Info("weekly digest sent", "user", r.ID, "items", content.items())
	}
	return errors.Join(failures...)
}

// siteNameFor is siteName without a request, for background mail.
func (a *App) siteNameFor(ctx context.Context) string {
	brand, err := a.store.LoadBranding(ctx, SiteBranding{Name: a.config.Name})
	if err == nil && brand.Name != "" {
		return brand.Name
	}
	return a.config.Name
}

// digestMessage renders a digest as plain text: no images, no tracking, and
// every link is to the forum itself.
func digestMessage(r digestRecipient, site, base, token string, page Page, from time.Time, c digestContent) smtp.Message {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("Hello %s,", r.Username)
	line("")
	line("Here is what happened on %s since %s.", site, page.Stamp(from.Unix()))
	section := func(title string, s digestSection, describe func(digestEntry) string) {
		if s.Total == 0 {
			return
		}
		line("")
		line("%s (%d)", title, s.Total)
		line("%s", strings.Repeat("-", len(title)+len(strconv.Itoa(s.Total))+3))
		for _, e := range s.Entries {
			line("- %s", describe(e))
			line("  %s", e.link(base))
		}
		if more := s.Total - len(s.Entries); more > 0 {
			line("- and %d more", more)
		}
	}
	section("Mentions", c.Mentions, func(e digestEntry) string {
		return fmt.Sprintf("%s mentioned you in %q (%s)", e.Author, e.Title, e.Board)
	})
	section("New conversations", c.Started, func(e digestEntry) string {
		return fmt.Sprintf("%q in %s, started by %s", e.Title, e.Board, e.Author)
	})
	section("Conversations with new replies", c.Replies, func(e digestEntry) string {
		replies := "1 new reply"
		if e.Count != 1 {
			replies = fmt.Sprintf("%d new replies", e.Count)
		}
		return fmt.Sprintf("%q in %s: %s", e.Title, e.Board, replies)
	})
	section("Polls closing soon", c.Polls, func(e digestEntry) string {
		vote := "you have not voted"
		if e.Voted {
			vote = "you have voted"
		}
		return fmt.Sprintf("%s (%q in %s) closes %s; %s", e.Question, e.Title, e.Board, page.Stamp(e.At), vote)
	})
	line("")
	line("-- ")
	line("You get this weekly digest because you turned it on. Change the day or time:")
	line("%s/account#account-digest", base)
	line("")
	line("Stop weekly digests with one click:")
	line("%s/digest/unsubscribe?%s", base, url.Values{"member": {strconv.FormatInt(r.ID, 10)}, "token": {token}}.Encode())
	return smtp.Message{To: r.Email, Subject: "Your week on " + site, Body: b.String()}
}

func (a *App) saveDigestPreference(w http.ResponseWriter, r *http.Request) {
	user := state(r).User
	for _, field := range []string{"digest", "day", "hour"} {
		if len(r.PostForm[field]) > 1 {
			a.fail(w, r, http.StatusBadRequest, "Send each field once.")
			return
		}
	}
	choice := r.PostForm.Get("digest")
	day, dayErr := strconv.Atoi(r.PostForm.Get("day"))
	hour, hourErr := strconv.Atoi(r.PostForm.Get("hour"))
	if choice != "on" && choice != "off" || dayErr != nil || hourErr != nil {
		a.fail(w, r, http.StatusUnprocessableEntity, errDigestSchedule.Error())
		return
	}
	if choice == "on" && !a.digestAvailable() {
		a.fail(w, r, http.StatusConflict, "Weekly digests are not available on this forum.")
		return
	}
	if choice == "on" && user.Email == "" {
		a.render(w, r, http.StatusUnprocessableEntity, a.accountPage(r, errNoEmail.Error(), "", ""))
		return
	}
	err := a.store.setDigestSchedule(r.Context(), user.ID, digestSchedule{Enabled: choice == "on", Day: day, Hour: hour}, a.clock())
	if errors.Is(err, errDigestSchedule) {
		a.fail(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	if choice == "on" {
		// Digests go only to a confirmed address; ask the owner of this one.
		switch email, err := a.sendEmailConfirmation(r, user.ID); {
		case errors.Is(err, errConfirmTooSoon):
			a.redirect(w, r, "/account?saved=digest-pending#account-digest")
			return
		case err != nil:
			a.render(w, r, http.StatusBadGateway, a.accountPage(r, "Your digest setting was saved, but the confirmation email could not be sent. Use Send again in a while.", "", user.Email))
			return
		case email != "":
			a.redirect(w, r, "/account?saved=digest-confirm#account-digest")
			return
		}
	}
	a.redirect(w, r, "/account?saved=digest#account-digest")
}

// unsubscribeTarget reads and checks the signed link. It reports 0 for a
// link that is not valid.
func (a *App) unsubscribeTarget(r *http.Request) (int64, error) {
	values := r.URL.Query()
	if r.Method == http.MethodPost {
		values = r.PostForm
	}
	id, err := strconv.ParseInt(values.Get("member"), 10, 64)
	if err != nil || len(values["member"]) != 1 || len(values["token"]) != 1 {
		return 0, nil
	}
	key, err := a.store.digestKey(r.Context())
	if err != nil {
		return 0, err
	}
	if !validUnsubscribe(key, id, values.Get("token")) {
		return 0, nil
	}
	return id, nil
}

// showUnsubscribe confirms before turning digests off, since mail scanners
// open links on their own. The form needs no sign-in.
func (a *App) showUnsubscribe(w http.ResponseWriter, r *http.Request) {
	id, err := a.unsubscribeTarget(r)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if id == 0 {
		a.fail(w, r, http.StatusNotFound, "This unsubscribe link is not valid. You can turn the weekly digest off in your account.")
		return
	}
	a.render(w, r, http.StatusOK, Page{View: "unsubscribe", Title: "Stop weekly digests", Unsubscribe: unsubscribeForm{
		Member: id, Token: r.URL.Query().Get("token"),
	}})
}

type unsubscribeForm struct {
	Member int64
	Token  string
	Done   bool
}

func (a *App) unsubscribe(w http.ResponseWriter, r *http.Request) {
	id, err := a.unsubscribeTarget(r)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if id == 0 {
		a.fail(w, r, http.StatusNotFound, "This unsubscribe link is not valid. You can turn the weekly digest off in your account.")
		return
	}
	if _, err := a.store.db.ExecContext(r.Context(), "UPDATE users SET digest_enabled=0 WHERE id=?", id); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, Page{View: "unsubscribe", Title: "Weekly digests stopped", Unsubscribe: unsubscribeForm{Done: true}})
}
