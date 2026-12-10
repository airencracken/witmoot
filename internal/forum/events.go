// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/airencracken/comfylib/navigation"
)

const (
	eventPlaceLimit = 160
	maxEventGuests  = 10
)

// eventDraft holds the event fields as typed, so a refused form keeps them.
type eventDraft struct {
	Starts, Place, RespondBy string
}

type eventSpec struct {
	StartsAt  int64
	Place     string
	RespondBy int64
}

type eventResponse struct {
	Name   string
	Guests int
}

// Label is the member's name with any guests they bring.
func (r eventResponse) Label() string {
	if r.Guests > 0 {
		return fmt.Sprintf("%s (+%d)", r.Name, r.Guests)
	}
	return r.Name
}

// topicEvent is a conversation's "who's coming" event as one reader sees it.
type topicEvent struct {
	TopicID             int64
	StartsAt, RespondBy int64
	Place               string
	// Closed is true once the respond-by time, or else the start, has passed.
	Closed         bool
	Yes, Maybe, No []eventResponse
	// Coming counts members who said Yes and the guests they bring.
	Coming int
	// Mine is the reader's own answer, if any.
	Mine     string
	MyGuests int
}

var (
	errEventClosed = userError("Answers for this event are closed.")
	errEventAnswer = userError("Choose Yes, Maybe or No, with up to 10 guests on Yes.")
)

func parseEvent(draft eventDraft, location *time.Location, now time.Time) (*eventSpec, error) {
	starts, place, respondBy := strings.TrimSpace(draft.Starts), strings.TrimSpace(draft.Place), strings.TrimSpace(draft.RespondBy)
	if starts == "" && place == "" && respondBy == "" {
		return nil, nil
	}
	at, err := parseLocalTime(starts, location, now)
	if err != nil {
		return nil, userError("Choose when the event starts, in the next two years.")
	}
	if !validText(place, 0, eventPlaceLimit) || strings.ContainsFunc(place, unicode.IsControl) {
		return nil, userError("Keep the place to 160 characters on one line.")
	}
	event := &eventSpec{StartsAt: at, Place: place}
	if respondBy != "" {
		by, err := parseLocalTime(respondBy, location, now)
		if err != nil || by > at {
			return nil, userError("Choose a respond-by time before the event starts, or leave it empty.")
		}
		event.RespondBy = by
	}
	return event, nil
}

func addTopicEvent(ctx context.Context, tx *sql.Tx, topicID, postID int64, spec *eventSpec) error {
	if spec == nil {
		return nil
	}
	var respondBy any
	if spec.RespondBy > 0 {
		respondBy = spec.RespondBy
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO topic_events(topic_id,post_id,starts_at,place,respond_by) VALUES(?,?,?,?,?)", topicID, postID, spec.StartsAt, spec.Place, respondBy)
	return err
}

// eventClosed reports whether answers have closed at now.
func eventClosed(startsAt int64, respondBy sql.NullInt64, now int64) bool {
	if respondBy.Valid {
		return respondBy.Int64 <= now
	}
	return startsAt <= now
}

func (s *Store) event(ctx context.Context, id int64, reader *User) (*topicEvent, error) {
	readerID := int64(0)
	if reader != nil {
		readerID = reader.ID
	}
	event := &topicEvent{TopicID: id}
	var respondBy sql.NullInt64
	err := s.db.QueryRowContext(ctx, visibleTopics+`
SELECT e.starts_at,e.place,e.respond_by FROM visible_topics t JOIN topic_events e ON e.topic_id=t.id
JOIN posts post ON post.id=e.post_id WHERE t.id=? AND NOT post.removed`, append(readerArgs(reader), id)...).Scan(&event.StartsAt, &event.Place, &respondBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	event.RespondBy = respondBy.Int64
	event.Closed = eventClosed(event.StartsAt, respondBy, time.Now().Unix())
	type answer struct {
		user         int64
		name, choice string
		guests       int
	}
	answers, err := collect(ctx, s.db, `SELECT r.user_id,u.username,r.answer,r.guests FROM event_responses r JOIN users u ON u.id=r.user_id
WHERE r.topic_id=? AND u.deleted=0 ORDER BY u.username COLLATE NOCASE, u.id`, []any{id}, func(rows *sql.Rows) (a answer, err error) {
		return a, rows.Scan(&a.user, &a.name, &a.choice, &a.guests)
	})
	if err != nil {
		return nil, err
	}
	for _, a := range answers {
		response := eventResponse{Name: a.name}
		switch a.choice {
		case "yes":
			response.Guests = a.guests
			event.Yes = append(event.Yes, response)
			event.Coming += 1 + a.guests
		case "maybe":
			event.Maybe = append(event.Maybe, response)
		default:
			event.No = append(event.No, response)
		}
		if a.user == readerID && readerID != 0 {
			event.Mine, event.MyGuests = a.choice, response.Guests
		}
	}
	return event, nil
}

// MyAnswer describes the reader's own answer, such as "Yes, with 2 guests".
// The browser and the SSH reader both show it.
func (e topicEvent) MyAnswer() string {
	switch e.Mine {
	case "yes":
		switch e.MyGuests {
		case 0:
			return "Yes"
		case 1:
			return "Yes, with 1 guest"
		}
		return fmt.Sprintf("Yes, with %d guests", e.MyGuests)
	case "maybe":
		return "Maybe"
	case "no":
		return "No"
	}
	return ""
}

// Headcount summarises the answers, such as "6 coming, 2 maybe".
func (e topicEvent) Headcount() string {
	if len(e.Yes)+len(e.Maybe)+len(e.No) == 0 {
		return "No answers yet"
	}
	text := fmt.Sprintf("%d coming, %d maybe", e.Coming, len(e.Maybe))
	if len(e.No) > 0 {
		text += fmt.Sprintf(", %d not coming", len(e.No))
	}
	return text
}

// Names joins the labels of one group of answers.
func (e topicEvent) Names(group []eventResponse) string {
	labels := make([]string, len(group))
	for i, response := range group {
		labels[i] = response.Label()
	}
	return strings.Join(labels, ", ")
}

// respondToEvent saves actor's answer, replacing any earlier one.
func (s *Store) respondToEvent(ctx context.Context, topic, actor int64, answer string, guests int) error {
	if answer != "yes" && answer != "maybe" && answer != "no" || guests < 0 || guests > maxEventGuests || answer != "yes" && guests != 0 {
		return errEventAnswer
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := participantTopic(ctx, tx, topic, actor); err != nil {
		return err
	}
	var startsAt int64
	var respondBy sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT e.starts_at,e.respond_by FROM topic_events e JOIN posts post ON post.id=e.post_id WHERE e.topic_id=? AND NOT post.removed", topic).Scan(&startsAt, &respondBy); err != nil {
		return err
	}
	if eventClosed(startsAt, respondBy, time.Now().Unix()) {
		return errEventClosed
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO event_responses(topic_id,user_id,answer,guests) VALUES(?,?,?,?)
ON CONFLICT(topic_id,user_id) DO UPDATE SET answer=excluded.answer, guests=excluded.guests`, topic, actor, answer, guests); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) respondToEvent(w http.ResponseWriter, r *http.Request) {
	answers, counts := r.PostForm["answer"], r.PostForm["guests"]
	if len(answers) != 1 || len(counts) > 1 {
		a.fail(w, r, http.StatusBadRequest, errEventAnswer.Error())
		return
	}
	guests := 0
	if len(counts) == 1 && strings.TrimSpace(counts[0]) != "" {
		var err error
		guests, err = strconv.Atoi(strings.TrimSpace(counts[0]))
		if err != nil || guests < 0 || guests > maxEventGuests {
			a.fail(w, r, http.StatusBadRequest, errEventAnswer.Error())
			return
		}
	}
	answer := answers[0]
	if answer != "yes" {
		guests = 0 // The guest field only counts with Yes.
	}
	id := pathID(r)
	err := a.store.respondToEvent(r.Context(), id, state(r).User.ID, answer, guests)
	switch {
	case errors.Is(err, errEventClosed):
		a.fail(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, errEventAnswer):
		a.fail(w, r, http.StatusBadRequest, err.Error())
	case err != nil:
		a.storeError(w, r, err)
	default:
		a.redirect(w, r, navigation.Link(fmt.Sprintf("/topics/%d#event", id), readingList(navigation.Return(r.URL.Query()))))
	}
}

// eventResponses serves the answers block on its own for HTMX refreshes.
func (a *App) eventResponses(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") != "true" {
		a.redirect(w, r, fmt.Sprintf("/topics/%d#event", pathID(r)))
		return
	}
	topic, err := a.store.Topic(r.Context(), pathID(r), state(r).User)
	var event *topicEvent
	if err == nil {
		event, err = a.store.event(r.Context(), topic.ID, state(r).User)
	}
	a.renderFragment(w, r, "event-responses", Page{Topic: topic, Event: event}, event != nil, err)
}
