// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/airencracken/comfylib/navigation"
)

const (
	maxPollChoices    = 10
	pollQuestionLimit = 160
	pollChoiceLimit   = 120
)

type pollDraft struct {
	Question string
	Options  string
	Closes   string
	Multiple bool
}

type pollSpec struct {
	Question string
	Choices  []string
	Multiple bool
	// ClosesAt is a Unix time, or zero for a poll that stays open until closed.
	ClosesAt int64
}

type pollChoice struct {
	Position int
	Label    string
	Votes    int
	Percent  int
	Selected bool
	Voters   []string
}

// VoterList names the members who chose this answer, for display.
func (c pollChoice) VoterList() string { return strings.Join(c.Voters, ", ") }

type topicPoll struct {
	TopicID  int64
	Question string
	Multiple bool
	// Closed is true once the starter or an owner closed the poll, or its
	// closing time has passed.
	Closed   bool
	ClosesAt int64
	CanClose bool
	Choices  []pollChoice
	// Total counts ballots: one per voter in a single-choice poll, one per
	// chosen answer in a multiple-choice poll. Voters counts people.
	Total, Voters int
	Voted         bool
}

var (
	errPollClosed = userError("This poll is closed.")
	errPollChoice = userError("Choose from this poll's answers.")
)

func parsePoll(draft pollDraft, location *time.Location, now time.Time) (*pollSpec, error) {
	question, options, closes := strings.TrimSpace(draft.Question), strings.TrimSpace(draft.Options), strings.TrimSpace(draft.Closes)
	if question == "" && options == "" && closes == "" && !draft.Multiple {
		return nil, nil
	}
	if !validPollLine(question, pollQuestionLimit) {
		return nil, userError("Give the poll a question of up to 160 characters.")
	}
	poll := &pollSpec{Question: question, Multiple: draft.Multiple}
	for line := range strings.SplitSeq(options, "\n") {
		choice := strings.TrimSpace(line)
		if choice == "" {
			continue
		}
		if !validPollLine(choice, pollChoiceLimit) || len(poll.Choices) == maxPollChoices {
			return nil, userError("Use two to ten choices of up to 120 characters each.")
		}
		for _, prior := range poll.Choices {
			if strings.EqualFold(prior, choice) {
				return nil, userError("Each choice in a poll must be different.")
			}
		}
		poll.Choices = append(poll.Choices, choice)
	}
	if len(poll.Choices) < 2 {
		return nil, userError("Add at least two choices to the poll.")
	}
	if closes != "" {
		at, err := parseLocalTime(closes, location, now)
		if err != nil {
			return nil, userError("Choose a closing time for the poll in the next two years, or leave it empty.")
		}
		poll.ClosesAt = at
	}
	return poll, nil
}

func validPollLine(text string, limit int) bool {
	return validText(text, 1, limit) && !strings.ContainsFunc(text, unicode.IsControl)
}

func addTopicPoll(ctx context.Context, tx *sql.Tx, topicID, postID int64, spec *pollSpec) error {
	if spec == nil {
		return nil
	}
	var closes any
	if spec.ClosesAt > 0 {
		closes = spec.ClosesAt
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO topic_polls(topic_id,post_id,question,multiple,closes_at) VALUES(?,?,?,?,?)", topicID, postID, spec.Question, spec.Multiple, closes); err != nil {
		return err
	}
	for i, choice := range spec.Choices {
		if _, err := tx.ExecContext(ctx, "INSERT INTO poll_choices(topic_id,position,label) VALUES(?,?,?)", topicID, i+1, choice); err != nil {
			return err
		}
	}
	return nil
}

// pollPercents shares base among counts. A single-choice poll uses the
// largest remainder method so the shares add up to exactly 100. A
// multiple-choice poll rounds each answer's share of voters on its own, so
// its shares can add up to more than 100.
func pollPercents(counts []int, base int, multiple bool) []int {
	percents := make([]int, len(counts))
	if base <= 0 {
		return percents
	}
	if multiple {
		for i, count := range counts {
			percents[i] = (count*200 + base) / (2 * base)
		}
		return percents
	}
	remainders := make([]int, len(counts))
	given := 0
	for i, count := range counts {
		percents[i] = count * 100 / base
		remainders[i] = count * 100 % base
		given += percents[i]
	}
	for ; given < 100; given++ {
		best := -1
		for i, remainder := range remainders {
			if remainder > 0 && (best < 0 || remainder > remainders[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		percents[best]++
		remainders[best] = 0
	}
	return percents
}

func (s *Store) poll(ctx context.Context, id int64, reader *User) (*topicPoll, error) {
	readerID := int64(0)
	if reader != nil {
		readerID = reader.ID
	}
	poll := &topicPoll{TopicID: id}
	var author int64
	var closed bool
	var closesAt sql.NullInt64
	err := s.db.QueryRowContext(ctx, visibleTopics+`
SELECT p.question,p.closed,p.multiple,p.closes_at,post.author_id
FROM visible_topics t JOIN topic_polls p ON p.topic_id=t.id JOIN posts post ON post.id=p.post_id
WHERE t.id=? AND NOT post.removed`, append(readerArgs(reader), id)...).Scan(&poll.Question, &closed, &poll.Multiple, &closesAt, &author)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	poll.ClosesAt = closesAt.Int64
	poll.Closed = closed || closesAt.Valid && closesAt.Int64 <= time.Now().Unix()
	poll.CanClose = reader != nil && (reader.ID == author || reader.Role == "owner")
	type ballot struct {
		choice int
		voter  int64
		name   string
	}
	poll.Choices, err = collect(ctx, s.db, "SELECT position,label FROM poll_choices WHERE topic_id=? ORDER BY position", []any{id}, func(rows *sql.Rows) (c pollChoice, err error) {
		return c, rows.Scan(&c.Position, &c.Label)
	})
	if err != nil {
		return nil, err
	}
	ballots, err := collect(ctx, s.db, `SELECT v.choice,v.user_id,u.username FROM poll_votes v JOIN users u ON u.id=v.user_id
WHERE v.topic_id=? AND u.deleted=0 ORDER BY u.username COLLATE NOCASE, u.id`, []any{id}, func(rows *sql.Rows) (b ballot, err error) {
		return b, rows.Scan(&b.choice, &b.voter, &b.name)
	})
	if err != nil {
		return nil, err
	}
	at := make(map[int]int, len(poll.Choices))
	for i, choice := range poll.Choices {
		at[choice.Position] = i
	}
	voters := map[int64]bool{}
	for _, b := range ballots {
		i, ok := at[b.choice]
		if !ok {
			continue
		}
		choice := &poll.Choices[i]
		choice.Votes++
		choice.Voters = append(choice.Voters, b.name)
		if b.voter == readerID && readerID != 0 {
			choice.Selected, poll.Voted = true, true
		}
		voters[b.voter] = true
		poll.Total++
	}
	poll.Voters = len(voters)
	counts := make([]int, len(poll.Choices))
	for i, choice := range poll.Choices {
		counts[i] = choice.Votes
	}
	base := poll.Total
	if poll.Multiple {
		base = poll.Voters
	}
	for i, percent := range pollPercents(counts, base, poll.Multiple) {
		poll.Choices[i].Percent = percent
	}
	return poll, nil
}

// participantTopic checks, inside tx, that actor is an active member who can
// read the conversation and post on its board. Votes and event answers obey
// the same rules as replies.
func participantTopic(ctx context.Context, tx *sql.Tx, topic, actor int64) (User, error) {
	if _, err := canWrite(ctx, tx, actor); err != nil {
		return User{}, err
	}
	user := User{ID: actor}
	if err := tx.QueryRowContext(ctx, "SELECT role FROM users WHERE id=?", actor).Scan(&user.Role); err != nil {
		return User{}, err
	}
	t, err := readTopic(ctx, tx, topic, &user)
	if err != nil {
		return User{}, err
	}
	return user, boardWriteError(t.BoardAccess, t.BoardArchived)
}

type pollState struct {
	closed, multiple bool
	author           int64
}

func pollForParticipant(ctx context.Context, tx *sql.Tx, topic, actor int64) (User, pollState, error) {
	user, err := participantTopic(ctx, tx, topic, actor)
	if err != nil {
		return user, pollState{}, err
	}
	var state pollState
	var closesAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT p.closed,p.multiple,p.closes_at,post.author_id FROM topic_polls p JOIN posts post ON post.id=p.post_id WHERE p.topic_id=? AND NOT post.removed", topic).Scan(&state.closed, &state.multiple, &closesAt, &state.author); err != nil {
		return user, state, err
	}
	state.closed = state.closed || closesAt.Valid && closesAt.Int64 <= time.Now().Unix()
	return user, state, nil
}

// votePoll replaces actor's ballot with choices in one transaction, so a
// changed vote never counts twice and a refused vote leaves the old one.
func (s *Store) votePoll(ctx context.Context, topic, actor int64, choices []int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	_, poll, err := pollForParticipant(ctx, tx, topic, actor)
	if err != nil {
		return err
	}
	if poll.closed {
		return errPollClosed
	}
	if len(choices) == 0 || len(choices) > maxPollChoices || !poll.multiple && len(choices) != 1 {
		return errPollChoice
	}
	seen := map[int]bool{}
	for _, choice := range choices {
		if seen[choice] {
			return errPollChoice
		}
		seen[choice] = true
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM poll_votes WHERE topic_id=? AND user_id=?", topic, actor); err != nil {
		return err
	}
	for _, choice := range choices {
		result, err := tx.ExecContext(ctx, `INSERT INTO poll_votes(topic_id,user_id,choice)
SELECT topic_id,?,position FROM poll_choices WHERE topic_id=? AND position=?`, actor, topic, choice)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return errPollChoice
		}
	}
	return tx.Commit()
}

// closeTopicPoll lets the poll's starter or an owner close it early.
func (s *Store) closeTopicPoll(ctx context.Context, topic, actor int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	user, poll, err := pollForParticipant(ctx, tx, topic, actor)
	if err != nil {
		return err
	}
	if actor != poll.author && user.Role != "owner" {
		return errOwner
	}
	if _, err := tx.ExecContext(ctx, "UPDATE topic_polls SET closed=1 WHERE topic_id=?", topic); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) vote(w http.ResponseWriter, r *http.Request) {
	values := r.PostForm["choice"]
	if len(values) == 0 || len(values) > maxPollChoices {
		a.fail(w, r, http.StatusBadRequest, "Choose an answer in the poll.")
		return
	}
	choices := make([]int, 0, len(values))
	for _, value := range values {
		choice, err := strconv.Atoi(value)
		if err != nil || choice < 1 || choice > maxPollChoices {
			a.fail(w, r, http.StatusBadRequest, errPollChoice.Error())
			return
		}
		choices = append(choices, choice)
	}
	id := pathID(r)
	a.afterPollChange(w, r, id, a.store.votePoll(r.Context(), id, state(r).User.ID, choices))
}

func (a *App) closePoll(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	a.afterPollChange(w, r, id, a.store.closeTopicPoll(r.Context(), id, state(r).User.ID))
}

func (a *App) afterPollChange(w http.ResponseWriter, r *http.Request, id int64, err error) {
	switch {
	case errors.Is(err, errPollClosed):
		a.fail(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, errPollChoice):
		a.fail(w, r, http.StatusBadRequest, err.Error())
	case err != nil:
		a.storeError(w, r, err)
	default:
		a.redirect(w, r, navigation.Link(fmt.Sprintf("/topics/%d#poll", id), readingList(navigation.Return(r.URL.Query()))))
	}
}

// pollResults serves the results block on its own so open pages can refresh
// the counts. Status 286 tells HTMX to stop asking once the poll is gone.
func (a *App) pollResults(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") != "true" {
		a.redirect(w, r, fmt.Sprintf("/topics/%d#poll", pathID(r)))
		return
	}
	topic, err := a.store.Topic(r.Context(), pathID(r), state(r).User)
	var poll *topicPoll
	if err == nil {
		poll, err = a.store.poll(r.Context(), topic.ID, state(r).User)
	}
	a.renderFragment(w, r, "poll-results", Page{Topic: topic, Poll: poll}, poll != nil, err)
}

// renderFragment draws one named block for an HTMX refresh. A missing or
// hidden record ends the refresh without saying which it was.
func (a *App) renderFragment(w http.ResponseWriter, r *http.Request, name string, p Page, found bool, err error) {
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		a.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err != nil || !found {
		w.WriteHeader(286)
		return
	}
	p.User, p.CSRF, p.timezone = state(r).User, state(r).CSRF, time.UTC
	if p.User != nil {
		p.timezone = displayTimezone(p.User.Timezone)
	}
	if err := a.templates.ExecuteTemplate(w, name, p); err != nil {
		slog.Error("render fragment", "name", name, "error", err)
	}
}
