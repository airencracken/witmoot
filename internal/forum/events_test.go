// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"time"
)

// eventTopic starts a conversation with an event on the fixture's board.
func eventTopic(t *testing.T, f accessFixture, author int64, spec eventSpec) int64 {
	t.Helper()
	id, err := f.app.store.createTopic(t.Context(), f.boardID, author, "Gathering", "Opening post", AudienceMembers, topicExtras{Event: &spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEventAuthorizationAndResponses(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	if err := s.SetTimezone(t.Context(), f.writer.ID, "America/New_York"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTimezone(t.Context(), f.reader.ID, "Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	writer := sessionClient(t, f.app, f.writer)
	reader := sessionClient(t, f.app, f.reader)
	outsider := sessionClient(t, f.app, f.outsider)
	guest := sessionClient(t, f.app, nil)
	starts := time.Now().In(displayTimezone("America/New_York")).Add(48 * time.Hour).Truncate(time.Hour)
	compose := "/boards/" + strconv.FormatInt(f.boardID, 10) + "/new"
	start := writer.post(compose, url.Values{
		"title": {"Picnic"}, "body": {"Bring a blanket."}, "audience": {"members"},
		"event_starts": {starts.Format("2006-01-02T15:04")}, "event_place": {"The <park>"},
	})
	requireStatus(t, start, 303)
	path := start.Header().Get("Location")
	id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/topics/"), 10, 64)
	event, err := s.event(t.Context(), id, f.writer)
	if err != nil || event == nil || event.StartsAt != starts.Unix() || event.Place != "The <park>" {
		t.Fatalf("event not saved in the starter's timezone: %+v %v", event, err)
	}
	writerPage := writer.request("GET", path, nil, nil).Body.String()
	readerPage := reader.request("GET", path, nil, nil).Body.String()
	if !strings.Contains(writerPage, starts.Format("15:04 MST")) || !strings.Contains(readerPage, starts.In(displayTimezone("Asia/Tokyo")).Format("15:04 JST")) {
		t.Fatal("event time is not shown in each viewer's timezone")
	}
	if !strings.Contains(writerPage, "The &lt;park&gt;") || !strings.Contains(writerPage, "Save answer") || !strings.Contains(writerPage, "No answers yet") ||
		!strings.Contains(writerPage, `class="event-heading"`) || strings.Contains(readerPage, "Save answer") {
		t.Fatal("event card missing, unescaped, or offered to a read-only member")
	}
	respond := path + "/event/respond"
	requireStatus(t, outsider.request("GET", path, nil, nil), 404)
	requireStatus(t, outsider.post(respond, url.Values{"answer": {"yes"}}), 404)
	requireStatus(t, guest.post(respond, url.Values{"answer": {"yes"}}), 303)
	requireStatus(t, reader.post(respond, url.Values{"answer": {"yes"}}), 403)
	requireStatus(t, writer.request("POST", respond, url.Values{"answer": {"yes"}}, nil), 403)
	requireStatus(t, writer.post(respond, url.Values{"answer": {"yes"}, "guests": {"2"}}), 303)
	page := writer.request("GET", path, nil, nil).Body.String()
	if !strings.Contains(page, "3 coming, 0 maybe") || !strings.Contains(page, "writer (&#43;2)") || !strings.Contains(page, "Change your answer") {
		t.Fatal("headcount does not include the member and their guests")
	}
	requireStatus(t, writer.post(respond, url.Values{"answer": {"maybe"}, "guests": {"4"}}), 303)
	event, _ = s.event(t.Context(), id, f.writer)
	if event.Coming != 0 || len(event.Maybe) != 1 || event.Mine != "maybe" || event.MyGuests != 0 || len(event.Yes) != 0 {
		t.Fatalf("changing an answer kept the old one or its guests: %+v", event)
	}
	if e, err := s.event(t.Context(), id, f.outsider); err != nil || e != nil {
		t.Fatal("hidden event was readable through the store", err)
	}
}

func TestEventAdversarialAnswers(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	respond := fmt.Sprintf("/topics/%d/event/respond", id)
	for name, form := range map[string]url.Values{
		"no answer":      {},
		"unknown answer": {"answer": {"perhaps"}},
		"upper case":     {"answer": {"YES"}},
		"two answers":    {"answer": {"yes", "no"}},
		"negative":       {"answer": {"yes"}, "guests": {"-1"}},
		"too many":       {"answer": {"yes"}, "guests": {"11"}},
		"huge":           {"answer": {"yes"}, "guests": {"99999999999999999999"}},
		"text":           {"answer": {"yes"}, "guests": {"two"}},
		"fraction":       {"answer": {"yes"}, "guests": {"1.5"}},
		"two counts":     {"answer": {"yes"}, "guests": {"1", "2"}},
		"html":           {"answer": {"<script>"}},
	} {
		if got := writer.post(respond, form).Code; got != 400 {
			t.Fatalf("%s accepted with status %d", name, got)
		}
	}
	var answers int
	if err := f.app.store.db.QueryRow("SELECT count(*) FROM event_responses").Scan(&answers); err != nil || answers != 0 {
		t.Fatal("refused answers were saved", answers, err)
	}
	requireStatus(t, writer.post(respond, url.Values{"answer": {"no"}, "guests": {"3"}}), 303)
	requireStatus(t, writer.post(respond, url.Values{"answer": {"yes"}, "guests": {""}}), 303)
	requireStatus(t, writer.post(respond, url.Values{"answer": {"yes"}, "guests": {" 10 "}}), 303)
	event, _ := f.app.store.event(t.Context(), id, f.writer)
	if event.Coming != 11 || event.MyGuests != 10 {
		t.Fatalf("guest count not saved: %+v", event)
	}
	for _, err := range []error{
		f.app.store.respondToEvent(t.Context(), id, f.writer.ID, "maybe", 1),
		f.app.store.respondToEvent(t.Context(), id, f.writer.ID, "yes", -1),
		f.app.store.respondToEvent(t.Context(), id, f.writer.ID, "yes", maxEventGuests+1),
		f.app.store.respondToEvent(t.Context(), id, f.writer.ID, "", 0),
	} {
		if !errors.Is(err, errEventAnswer) {
			t.Fatalf("store accepted an invalid answer: %v", err)
		}
	}
}

func TestEventAnswersCloseAtRespondByOrStart(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	writer := sessionClient(t, f.app, f.writer)
	now := time.Now()
	withDeadline := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: now.Add(48 * time.Hour).Unix(), RespondBy: now.Add(24 * time.Hour).Unix()})
	plain := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: now.Add(time.Hour).Unix()})
	for _, id := range []int64{withDeadline, plain} {
		requireStatus(t, writer.post(fmt.Sprintf("/topics/%d/event/respond", id), url.Values{"answer": {"yes"}}), 303)
	}
	if page := writer.request("GET", fmt.Sprintf("/topics/%d", withDeadline), nil, nil).Body.String(); !strings.Contains(page, "Respond by <time") {
		t.Fatal("respond-by time not shown")
	}
	if _, err := s.db.Exec("UPDATE topic_events SET respond_by=? WHERE topic_id=?", now.Add(-time.Minute).Unix(), withDeadline); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE topic_events SET starts_at=? WHERE topic_id=?", now.Add(-time.Minute).Unix(), plain); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{withDeadline, plain} {
		requireStatus(t, writer.post(fmt.Sprintf("/topics/%d/event/respond", id), url.Values{"answer": {"no"}}), 409)
		event, err := s.event(t.Context(), id, f.writer)
		if err != nil || !event.Closed || event.Mine != "yes" {
			t.Fatalf("a late answer changed the event: %+v %v", event, err)
		}
		if page := writer.request("GET", fmt.Sprintf("/topics/%d", id), nil, nil).Body.String(); strings.Contains(page, "Save answer") || !strings.Contains(page, "Answers are closed") {
			t.Fatal("closed event still offers the answer form")
		}
	}
}

func TestEventRespectsSuspensionArchivesAndRemovedPosts(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	ctx := t.Context()
	s := f.app.store
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	if _, err := s.db.Exec("UPDATE users SET suspended=1 WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(ctx, id, f.writer.ID, "yes", 0); !errors.Is(err, errSuspended) {
		t.Fatalf("suspended member answered: %v", err)
	}
	if _, err := s.db.Exec("UPDATE users SET suspended=0 WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(ctx, id, f.reader.ID, "yes", 0); !errors.Is(err, errReadOnly) {
		t.Fatalf("read-only member answered: %v", err)
	}
	if err := s.respondToEvent(ctx, id, f.outsider.ID, "yes", 0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("outsider reached a hidden event: %v", err)
	}
	if err := s.respondToEvent(ctx, f.topicID, f.writer.ID, "yes", 0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("answered a conversation without an event: %v", err)
	}
	if _, err := s.db.Exec("UPDATE boards SET archived=1 WHERE id=?", f.boardID); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, sessionClient(t, f.app, f.writer).post(fmt.Sprintf("/topics/%d/event/respond", id), url.Values{"answer": {"yes"}}), 403)
	if _, err := s.db.Exec("UPDATE boards SET archived=0 WHERE id=?", f.boardID); err != nil {
		t.Fatal(err)
	}
	var postID, revision int64
	if err := s.db.QueryRow("SELECT post_id,(SELECT revision FROM posts WHERE id=post_id) FROM topic_events WHERE topic_id=?", id).Scan(&postID, &revision); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemovePost(ctx, f.owner.ID, postID, revision, false); err != nil {
		t.Fatal(err)
	}
	if event, err := s.event(ctx, id, f.owner); err != nil || event != nil {
		t.Fatal("removing the opening post kept its event", err)
	}
	if _, _, _, events, _ := extrasCount(t, s.db, id); events != 0 {
		t.Fatal("removing the opening post left its event stored")
	}
}

func TestEventDraftParsing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		draft eventDraft
		ok    bool
	}{
		{"empty", eventDraft{}, true},
		{"start only", eventDraft{Starts: "2026-12-12T18:00"}, true},
		{"everything", eventDraft{Starts: "2026-12-12T18:00", Place: "Our <house>", RespondBy: "2026-12-11T18:00"}, true},
		{"respond at start", eventDraft{Starts: "2026-12-12T18:00", RespondBy: "2026-12-12T18:00"}, true},
		{"place only", eventDraft{Place: "Somewhere"}, false},
		{"respond only", eventDraft{RespondBy: "2026-12-11T18:00"}, false},
		{"past start", eventDraft{Starts: "2026-12-01T18:00"}, false},
		{"too far", eventDraft{Starts: "2029-12-12T18:00"}, false},
		{"respond after start", eventDraft{Starts: "2026-12-12T18:00", RespondBy: "2026-12-12T18:01"}, false},
		{"respond in past", eventDraft{Starts: "2026-12-12T18:00", RespondBy: "2026-12-08T18:00"}, false},
		{"long place", eventDraft{Starts: "2026-12-12T18:00", Place: strings.Repeat("p", 161)}, false},
		{"longest place", eventDraft{Starts: "2026-12-12T18:00", Place: strings.Repeat("ü", 160)}, true},
		{"newline place", eventDraft{Starts: "2026-12-12T18:00", Place: "Line\nbreak"}, false},
		{"nul place", eventDraft{Starts: "2026-12-12T18:00", Place: "a\x00"}, false},
		{"malformed", eventDraft{Starts: "12/12/2026 6pm"}, false},
		{"date only", eventDraft{Starts: "2026-12-12"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event, err := parseEvent(tc.draft, time.UTC, now)
			if (err == nil) != tc.ok {
				t.Fatalf("parseEvent(%+v) = %+v, %v", tc.draft, event, err)
			}
		})
	}
}

func TestEventSchemaRefusesInvalidRows(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	for _, statement := range []string{
		fmt.Sprintf("INSERT INTO event_responses VALUES(%d,%d,'no',1)", id, f.writer.ID),
		fmt.Sprintf("INSERT INTO event_responses VALUES(%d,%d,'yes',11)", id, f.writer.ID),
		fmt.Sprintf("INSERT INTO event_responses VALUES(%d,%d,'yes',-1)", id, f.writer.ID),
		fmt.Sprintf("INSERT INTO event_responses VALUES(%d,%d,'perhaps',0)", id, f.writer.ID),
		fmt.Sprintf("INSERT INTO event_responses VALUES(%d,%d,'yes',0)", f.topicID, f.writer.ID),
		fmt.Sprintf("UPDATE topic_events SET respond_by=starts_at+1 WHERE topic_id=%d", id),
		fmt.Sprintf("UPDATE topic_events SET place='%s' WHERE topic_id=%d", strings.Repeat("x", 161), id),
		fmt.Sprintf("UPDATE topic_events SET starts_at=0 WHERE topic_id=%d", id),
	} {
		if _, err := f.app.store.db.Exec(statement); err == nil {
			t.Fatalf("schema accepted %s", statement)
		}
	}
}

func TestEventHeadcountProperty(t *testing.T) {
	t.Parallel()
	if err := quick.Check(func(raw []uint8) bool {
		var event topicEvent
		wantComing, answered := 0, 0
		for i, v := range raw {
			response := eventResponse{Name: fmt.Sprintf("m%d", i)}
			switch v % 3 {
			case 0:
				response.Guests = int(v) % (maxEventGuests + 1)
				event.Yes = append(event.Yes, response)
				event.Coming += 1 + response.Guests
				wantComing += 1 + response.Guests
			case 1:
				event.Maybe = append(event.Maybe, response)
			default:
				event.No = append(event.No, response)
			}
			answered++
		}
		summary := event.Headcount()
		if answered == 0 {
			return summary == "No answers yet"
		}
		return strings.HasPrefix(summary, fmt.Sprintf("%d coming, %d maybe", wantComing, len(event.Maybe))) &&
			strings.Contains(summary, "not coming") == (len(event.No) > 0)
	}, nil); err != nil {
		t.Fatal(err)
	}
}

// Through the store, the headcount equals Yes answers plus their guests,
// whatever order answers arrive in.
func TestEventStoredHeadcountProperty(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	members := []*User{f.writer}
	for i := range 6 {
		members = append(members, boardWriter(t, f, fmt.Sprintf("guest-%d", i)))
	}
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	random := rand.New(rand.NewPCG(7, 11))
	type answer struct {
		choice string
		guests int
	}
	final := map[int64]answer{}
	for range 150 {
		member := members[random.IntN(len(members))]
		a := answer{choice: []string{"yes", "maybe", "no"}[random.IntN(3)]}
		if a.choice == "yes" {
			a.guests = random.IntN(maxEventGuests + 1)
		}
		if err := s.respondToEvent(t.Context(), id, member.ID, a.choice, a.guests); err != nil {
			t.Fatal(err)
		}
		final[member.ID] = a
	}
	event, err := s.event(t.Context(), id, f.writer)
	if err != nil {
		t.Fatal(err)
	}
	coming, yes, maybe, no := 0, 0, 0, 0
	for _, a := range final {
		switch a.choice {
		case "yes":
			yes++
			coming += 1 + a.guests
		case "maybe":
			maybe++
		default:
			no++
		}
	}
	if event.Coming != coming || len(event.Yes) != yes || len(event.Maybe) != maybe || len(event.No) != no {
		t.Fatalf("headcount %+v, want coming=%d yes=%d maybe=%d no=%d", event, coming, yes, maybe, no)
	}
}

func TestConcurrentEventAnswersKeepOneAnswerEach(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	members := []*User{f.writer}
	for i := range 5 {
		members = append(members, boardWriter(t, f, fmt.Sprintf("racer-%d", i)))
	}
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	var group sync.WaitGroup
	errs := make(chan error, len(members)*30)
	for i, member := range members {
		group.Add(1)
		go func() {
			defer group.Done()
			for round := range 30 {
				answer := []string{"yes", "maybe", "no"}[(i+round)%3]
				guests := 0
				if answer == "yes" {
					guests = round % 3
				}
				if err := s.respondToEvent(t.Context(), id, member.ID, answer, guests); err != nil {
					errs <- err
				}
			}
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	event, err := s.event(t.Context(), id, f.writer)
	if err != nil || len(event.Yes)+len(event.Maybe)+len(event.No) != len(members) {
		t.Fatalf("answers were duplicated or lost: %+v %v", event, err)
	}
}

func TestEventResponsesFragment(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	id := eventTopic(t, f, f.writer.ID, eventSpec{StartsAt: time.Now().Add(time.Hour).Unix()})
	if err := f.app.store.respondToEvent(t.Context(), id, f.writer.ID, "yes", 1); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/topics/%d/event/responses", id)
	hx := map[string]string{"HX-Request": "true"}
	w := sessionClient(t, f.app, f.reader).request("GET", path, nil, hx)
	requireStatus(t, w, 200)
	if body := w.Body.String(); !strings.Contains(body, "2 coming, 0 maybe") || !strings.Contains(body, "writer (&#43;1)") || strings.Contains(body, "<html") {
		t.Fatalf("responses fragment: %s", body)
	}
	requireStatus(t, sessionClient(t, f.app, f.reader).request("GET", path, nil, nil), 303)
	w = sessionClient(t, f.app, f.outsider).request("GET", path, nil, hx)
	requireStatus(t, w, 286)
	if w.Body.Len() != 0 {
		t.Fatal("hidden event fragment returned content")
	}
}
