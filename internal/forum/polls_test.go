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

// pollTopic starts a conversation with a poll on the fixture's private board.
func pollTopic(t *testing.T, f accessFixture, author int64, spec pollSpec) int64 {
	t.Helper()
	id, err := f.app.store.createTopic(t.Context(), f.boardID, author, "Poll: "+spec.Question, "Opening post", AudienceMembers, topicExtras{Poll: &spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// boardWriter adds a member with write access to the fixture's board.
func boardWriter(t *testing.T, f accessFixture, name string) *User {
	t.Helper()
	user := &User{ID: testMember(t, f.app.store, name), Role: "member"}
	if _, err := f.app.store.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'write')", f.boardID, user.ID); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestTopicPollAuthorizationAndVotes(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	reader := sessionClient(t, f.app, f.reader)
	outsider := sessionClient(t, f.app, f.outsider)
	owner := sessionClient(t, f.app, f.owner)
	guest := sessionClient(t, f.app, nil)
	compose := "/boards/" + strconv.FormatInt(f.boardID, 10) + "/new"
	post := url.Values{
		"title": {"Where to meet?"}, "body": {"Choose a venue."}, "audience": {"members"},
		"poll_question": {"Where should we meet <this week>?"}, "poll_choices": {"Library\nPark <b>"},
	}
	invalid := url.Values{"title": post["title"], "body": post["body"], "audience": post["audience"], "poll_question": post["poll_question"], "poll_choices": {"Park\npark"}}
	requireStatus(t, writer.post(compose, invalid), 422)
	start := writer.post(compose, post)
	requireStatus(t, start, 303)
	path := start.Header().Get("Location")
	if !strings.HasPrefix(path, "/topics/") {
		t.Fatalf("poll creation redirected to %q", path)
	}
	id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/topics/"), 10, 64)
	readPage := writer.request("GET", path, nil, nil)
	requireStatus(t, readPage, 200)
	body := readPage.Body.String()
	if !strings.Contains(body, "Where should we meet &lt;this week&gt;?") || !strings.Contains(body, "Park &lt;b&gt;") ||
		!strings.Contains(body, "Save vote") || !strings.Contains(body, "Votes are not anonymous") {
		t.Fatal("poll missing or rendered unescaped")
	}
	requireStatus(t, outsider.request("GET", path, nil, nil), 404)
	requireStatus(t, outsider.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 404)
	requireStatus(t, guest.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 303)
	requireStatus(t, reader.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 403)
	requireStatus(t, writer.request("POST", path+"/poll/vote", url.Values{"choice": {"1"}}, nil), 403)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1", "2"}}), 400)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"3"}}), 400)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"11"}}), 400)
	requireStatus(t, writer.post(path+"/poll/vote", nil), 400)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 303)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"2"}}), 303)
	if page := reader.request("GET", path, nil, nil).Body.String(); !strings.Contains(page, "Chosen by writer") || strings.Contains(page, "Save vote") {
		t.Fatal("read-only member cannot see who voted, or was offered the vote form")
	}
	poll, err := f.app.store.poll(t.Context(), id, f.writer)
	if err != nil || poll == nil || poll.Total != 1 || poll.Voters != 1 || poll.Choices[0].Votes != 0 || !poll.Choices[1].Selected || poll.Choices[1].Percent != 100 {
		t.Fatalf("changing a vote created another ballot: %+v, %v", poll, err)
	}
	requireStatus(t, reader.post(path+"/poll/close", nil), 403)
	requireStatus(t, owner.post(path+"/poll/close", nil), 303)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 409)
	if guestPoll, err := f.app.store.poll(t.Context(), id, f.outsider); err != nil || guestPoll != nil {
		t.Fatal("private poll was accessible through the store", err)
	}
	if page := writer.request("GET", path, nil, nil).Body.String(); !strings.Contains(page, "Poll closed") || strings.Contains(page, "Save vote") || strings.Contains(page, "Close poll") {
		t.Fatal("closed poll still offers voting")
	}
}

func TestPollCloseIsForTheStarterOrAnOwner(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	other := boardWriter(t, f, "other-writer")
	id := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Pizza?", Choices: []string{"Yes", "No"}})
	path := fmt.Sprintf("/topics/%d/poll/close", id)
	if page := sessionClient(t, f.app, other).request("GET", fmt.Sprintf("/topics/%d", id), nil, nil).Body.String(); strings.Contains(page, "Close poll") {
		t.Fatal("a member who did not start the poll was offered Close poll")
	}
	requireStatus(t, sessionClient(t, f.app, other).post(path, nil), 403)
	if poll, _ := f.app.store.poll(t.Context(), id, f.writer); poll.Closed {
		t.Fatal("another member closed the poll")
	}
	requireStatus(t, sessionClient(t, f.app, f.writer).post(path, nil), 303)
	if poll, _ := f.app.store.poll(t.Context(), id, f.writer); !poll.Closed {
		t.Fatal("the starter could not close the poll")
	}
}

func TestPollClosingTimeIsEnforced(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	future := time.Now().Add(time.Hour).Unix()
	id := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Movie night?", Choices: []string{"Friday", "Saturday"}, ClosesAt: future})
	page := writer.request("GET", fmt.Sprintf("/topics/%d", id), nil, nil).Body.String()
	if !strings.Contains(page, "Closes <time") || !strings.Contains(page, "Save vote") {
		t.Fatal("open poll does not show its closing time")
	}
	requireStatus(t, writer.post(fmt.Sprintf("/topics/%d/poll/vote", id), url.Values{"choice": {"1"}}), 303)
	if _, err := f.app.store.db.Exec("UPDATE topic_polls SET closes_at=? WHERE topic_id=?", time.Now().Add(-time.Second).Unix(), id); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, writer.post(fmt.Sprintf("/topics/%d/poll/vote", id), url.Values{"choice": {"2"}}), 409)
	poll, err := f.app.store.poll(t.Context(), id, f.writer)
	if err != nil || !poll.Closed || !poll.Choices[0].Selected || poll.Choices[1].Votes != 0 {
		t.Fatalf("a vote after the closing time changed the result: %+v %v", poll, err)
	}
}

func TestMultipleChoicePollsAndChoicesFromAnotherPoll(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	second := boardWriter(t, f, "second")
	small := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Which days?", Choices: []string{"Mon", "Tue"}, Multiple: true})
	large := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Which games?", Choices: []string{"Chess", "Go", "Cards"}, Multiple: true})
	vote := func(c *testClient, topic int64, choices ...string) int {
		return c.post(fmt.Sprintf("/topics/%d/poll/vote", topic), url.Values{"choice": choices}).Code
	}
	if got := vote(writer, small, "1", "2"); got != 303 {
		t.Fatalf("multiple choice vote refused: %d", got)
	}
	if got := vote(sessionClient(t, f.app, second), small, "2"); got != 303 {
		t.Fatalf("second voter refused: %d", got)
	}
	for name, choices := range map[string][]string{
		"duplicate":        {"1", "1"},
		"other poll":       {"3"},
		"mixed with other": {"1", "3"},
		"negative":         {"-1"},
		"zero":             {"0"},
		"text":             {"one"},
		"huge":             {"99999999999999999999"},
		"empty value":      {""},
	} {
		if got := vote(writer, small, choices...); got != 400 {
			t.Fatalf("%s choice accepted with status %d", name, got)
		}
	}
	poll, err := f.app.store.poll(t.Context(), small, f.writer)
	if err != nil || poll.Total != 3 || poll.Voters != 2 || poll.Choices[0].Votes != 1 || poll.Choices[1].Votes != 2 ||
		!poll.Choices[0].Selected || !poll.Choices[1].Selected || poll.Choices[0].Percent != 50 || poll.Choices[1].Percent != 100 {
		t.Fatalf("refused ballots changed the earlier vote: %+v %v", poll, err)
	}
	if poll.Choices[1].VoterList() != "second, writer" {
		t.Fatalf("voter names: %q", poll.Choices[1].VoterList())
	}
	if got := vote(writer, small, "1"); got != 303 {
		t.Fatal("narrowing a multiple choice vote failed")
	}
	if poll, _ := f.app.store.poll(t.Context(), small, f.writer); poll.Total != 2 || poll.Choices[1].Selected {
		t.Fatalf("changed multiple choice vote kept old choices: %+v", poll)
	}
	if poll, _ := f.app.store.poll(t.Context(), large, f.writer); poll.Total != 0 {
		t.Fatal("a vote leaked into another poll")
	}
	page := writer.request("GET", fmt.Sprintf("/topics/%d", small), nil, nil).Body.String()
	if !strings.Contains(page, `type="checkbox" name="choice"`) || !strings.Contains(page, "can add up to more than 100%") {
		t.Fatal("multiple choice poll did not render checkboxes and the percentage note")
	}
}

func TestPollRespectsSuspensionArchivesAndRemovedPosts(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	ctx := t.Context()
	s := f.app.store
	id := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Lunch?", Choices: []string{"Soup", "Salad"}})
	if _, err := s.db.Exec("UPDATE users SET suspended=1 WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(ctx, id, f.writer.ID, []int{1}); !errors.Is(err, errSuspended) {
		t.Fatalf("suspended member voted: %v", err)
	}
	if err := s.closeTopicPoll(ctx, id, f.writer.ID); !errors.Is(err, errSuspended) {
		t.Fatalf("suspended member closed a poll: %v", err)
	}
	if _, err := s.db.Exec("UPDATE users SET suspended=0 WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(ctx, id, f.reader.ID, []int{1}); !errors.Is(err, errReadOnly) {
		t.Fatalf("read-only member voted: %v", err)
	}
	if err := s.votePoll(ctx, id, f.outsider.ID, []int{1}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("outsider reached a hidden poll: %v", err)
	}
	if _, err := s.db.Exec("UPDATE boards SET archived=1 WHERE id=?", f.boardID); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, sessionClient(t, f.app, f.writer).post(fmt.Sprintf("/topics/%d/poll/vote", id), url.Values{"choice": {"1"}}), 403)
	requireStatus(t, sessionClient(t, f.app, f.owner).post(fmt.Sprintf("/topics/%d/poll/close", id), nil), 403)
	if _, err := s.db.Exec("UPDATE boards SET archived=0 WHERE id=?", f.boardID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(ctx, id, f.writer.ID, []int{1}); !errors.Is(err, errPersonal) {
		t.Fatalf("member voted in Personal mode: %v", err)
	}
	if err := s.SetMode(ctx, ModeOpen); err != nil {
		t.Fatal(err)
	}
	var postID, revision int64
	if err := s.db.QueryRow("SELECT post_id,(SELECT revision FROM posts WHERE id=post_id) FROM topic_polls WHERE topic_id=?", id).Scan(&postID, &revision); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemovePost(ctx, f.owner.ID, postID, revision, false); err != nil {
		t.Fatal(err)
	}
	if poll, err := s.poll(ctx, id, f.owner); err != nil || poll != nil {
		t.Fatal("removing the opening post kept its poll", err)
	}
	if polls, choices, _, _, _ := extrasCount(t, s.db, id); polls+choices != 0 {
		t.Fatal("removing the opening post left its poll stored")
	}
	requireStatus(t, sessionClient(t, f.app, f.writer).post(fmt.Sprintf("/topics/%d/poll/vote", id), url.Values{"choice": {"1"}}), 404)
}

func TestTopicPollCreationIsAtomic(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	spec, err := parsePoll(pollDraft{Question: "Valid question", Options: "One\nTwo"}, time.UTC, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_second_choice BEFORE INSERT ON poll_choices WHEN NEW.position=2
BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createTopic(t.Context(), f.boardID, f.writer.ID, "Rolled back", "Opening post", AudienceMembers, topicExtras{Poll: spec}, nil); err == nil {
		t.Fatal("saved a topic with a partial poll")
	}
	var topics, polls int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM topics WHERE title='Rolled back'),(SELECT count(*) FROM topic_polls)").Scan(&topics, &polls); err != nil || topics != 0 || polls != 0 {
		t.Fatal("failed poll left a partial conversation", topics, polls, err)
	}
	if err := s.votePoll(t.Context(), f.topicID, f.writer.ID, []int{1}); err == nil || errors.Is(err, errPollClosed) {
		t.Fatal("voted on a normal conversation", err)
	}
}

// A failing insert part-way through a ballot leaves the previous ballot whole.
func TestChangingAVoteIsTransactional(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	id := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Snacks?", Choices: []string{"Crisps", "Fruit", "Cake"}, Multiple: true})
	if err := s.votePoll(t.Context(), id, f.writer.ID, []int{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_cake BEFORE INSERT ON poll_votes WHEN NEW.choice=3
BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(t.Context(), id, f.writer.ID, []int{2, 3}); err == nil {
		t.Fatal("ballot with a failing choice was accepted")
	}
	poll, err := s.poll(t.Context(), id, f.writer)
	if err != nil || poll.Total != 1 || !poll.Choices[0].Selected || poll.Choices[1].Votes != 0 {
		t.Fatalf("a failed ballot replaced the earlier vote: %+v %v", poll, err)
	}
}

func TestConcurrentVotesNeverDoubleCount(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	single := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Single?", Choices: []string{"A", "B", "C"}})
	multiple := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Multiple?", Choices: []string{"A", "B", "C"}, Multiple: true})
	voters := []*User{f.writer}
	for i := range 5 {
		voters = append(voters, boardWriter(t, f, fmt.Sprintf("voter-%d", i)))
	}
	var group sync.WaitGroup
	errs := make(chan error, len(voters)*40)
	for i, voter := range voters {
		group.Add(1)
		go func() {
			defer group.Done()
			for round := range 20 {
				if err := s.votePoll(t.Context(), single, voter.ID, []int{(i+round)%3 + 1}); err != nil {
					errs <- err
				}
				if err := s.votePoll(t.Context(), multiple, voter.ID, []int{1, (i+round)%2 + 2}); err != nil {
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
	var rows, people int
	if err := s.db.QueryRow("SELECT count(*),count(DISTINCT user_id) FROM poll_votes WHERE topic_id=?", single).Scan(&rows, &people); err != nil || rows != len(voters) || people != len(voters) {
		t.Fatalf("single choice ballots: rows=%d people=%d err=%v", rows, people, err)
	}
	poll, err := s.poll(t.Context(), multiple, f.writer)
	if err != nil || poll.Voters != len(voters) || poll.Total != 2*len(voters) || poll.Choices[0].Votes != len(voters) {
		t.Fatalf("multiple choice ballots double counted: %+v %v", poll, err)
	}
}

func TestSingleChoiceSchemaRefusesASecondBallot(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	single := pollTopic(t, f, f.writer.ID, pollSpec{Question: "One?", Choices: []string{"A", "B"}})
	multiple := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Many?", Choices: []string{"A", "B"}, Multiple: true})
	for _, statement := range []string{
		fmt.Sprintf("INSERT INTO poll_votes VALUES(%d,%d,1),(%d,%d,2)", single, f.writer.ID, single, f.writer.ID),
		fmt.Sprintf("INSERT INTO poll_votes VALUES(%d,%d,3)", multiple, f.writer.ID),
		fmt.Sprintf("INSERT INTO poll_votes VALUES(%d,%d,1),(%d,%d,1)", multiple, f.writer.ID, multiple, f.writer.ID),
		fmt.Sprintf("INSERT INTO poll_choices VALUES(%d,11,'Eleventh')", multiple),
		fmt.Sprintf("INSERT INTO poll_choices VALUES(%d,3,'')", multiple),
		fmt.Sprintf("UPDATE topic_polls SET multiple=2 WHERE topic_id=%d", multiple),
		fmt.Sprintf("UPDATE topic_polls SET closes_at=0 WHERE topic_id=%d", multiple),
	} {
		if _, err := s.db.Exec(statement); err == nil {
			t.Fatalf("schema accepted %s", statement)
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("INSERT INTO poll_votes VALUES(%d,%d,1),(%d,%d,2)", multiple, f.writer.ID, multiple, f.writer.ID)); err != nil {
		t.Fatal("multiple choice poll refused two answers", err)
	}
}

func TestPollResultsFragment(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	id := pollTopic(t, f, f.writer.ID, pollSpec{Question: "Tea?", Choices: []string{"Green", "Black"}})
	if err := f.app.store.votePoll(t.Context(), id, f.writer.ID, []int{2}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/topics/%d/poll/results", id)
	hx := map[string]string{"HX-Request": "true"}
	w := sessionClient(t, f.app, f.reader).request("GET", path, nil, hx)
	requireStatus(t, w, 200)
	if body := w.Body.String(); !strings.Contains(body, `id="poll-results"`) || !strings.Contains(body, "Chosen by writer") ||
		!strings.Contains(body, "1 vote, 100%") || strings.Contains(body, "<html") {
		t.Fatalf("results fragment: %s", body)
	}
	requireStatus(t, sessionClient(t, f.app, f.reader).request("GET", path, nil, nil), 303)
	for _, user := range []*User{f.outsider, nil} {
		w := sessionClient(t, f.app, user).request("GET", path, nil, hx)
		if user == nil {
			if w.Code != 286 && w.Code != 200 || strings.Contains(w.Body.String(), "Green") {
				t.Fatalf("guest saw the private poll: %d %s", w.Code, w.Body.String())
			}
			continue
		}
		requireStatus(t, w, 286)
		if w.Body.Len() != 0 {
			t.Fatal("hidden poll fragment returned content")
		}
	}
	requireStatus(t, sessionClient(t, f.app, f.reader).request("GET", fmt.Sprintf("/topics/%d/poll/results", f.topicID), nil, hx), 286)
}

func TestPollDraftParsingProperty(t *testing.T) {
	t.Parallel()
	now := time.Now()
	if err := quick.Check(func(question, options string, multiple bool) bool {
		poll, err := parsePoll(pollDraft{Question: question, Options: options, Multiple: multiple}, time.UTC, now)
		if err != nil || poll == nil {
			return true
		}
		for i, line := range poll.Choices {
			if !validPollLine(line, pollChoiceLimit) || strings.TrimSpace(line) != line {
				return false
			}
			for _, prior := range poll.Choices[:i] {
				if strings.EqualFold(prior, line) {
					return false
				}
			}
		}
		return len(poll.Choices) >= 2 && len(poll.Choices) <= maxPollChoices && validPollLine(poll.Question, pollQuestionLimit) && poll.Multiple == multiple
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPollDraftAdversarialInputs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ten := ""
	for i := range 10 {
		ten += fmt.Sprintf("Choice %d\n", i)
	}
	for _, tc := range []struct {
		name  string
		draft pollDraft
		ok    bool
	}{
		{"empty", pollDraft{}, true},
		{"ten choices", pollDraft{Question: "Q", Options: ten}, true},
		{"eleven choices", pollDraft{Question: "Q", Options: ten + "Choice 10"}, false},
		{"one choice", pollDraft{Question: "Q", Options: "Only"}, false},
		{"blank lines only", pollDraft{Question: "Q", Options: "\n\n \n"}, false},
		{"no question", pollDraft{Options: "A\nB"}, false},
		{"multiple only", pollDraft{Multiple: true}, false},
		{"closing only", pollDraft{Closes: "2026-12-10T10:00"}, false},
		{"long question", pollDraft{Question: strings.Repeat("q", 161), Options: "A\nB"}, false},
		{"long choice", pollDraft{Question: "Q", Options: "A\n" + strings.Repeat("c", 121)}, false},
		{"longest choice", pollDraft{Question: "Q", Options: "A\n" + strings.Repeat("é", 120)}, true},
		{"duplicate", pollDraft{Question: "Q", Options: "Park\n PARK "}, false},
		{"control", pollDraft{Question: "Q", Options: "A\x07\nB"}, false},
		{"nul", pollDraft{Question: "Q\x00", Options: "A\nB"}, false},
		{"invalid utf8", pollDraft{Question: "Q", Options: "A\n\xff"}, false},
		{"html", pollDraft{Question: "<script>alert(1)</script>", Options: "<b>A</b>\nB"}, true},
		{"closing tomorrow", pollDraft{Question: "Q", Options: "A\nB", Closes: "2026-12-10T10:00"}, true},
		{"closing with seconds", pollDraft{Question: "Q", Options: "A\nB", Closes: "2026-12-10T10:00:30"}, true},
		{"closing in the past", pollDraft{Question: "Q", Options: "A\nB", Closes: "2026-12-09T11:59"}, false},
		{"closing too far", pollDraft{Question: "Q", Options: "A\nB", Closes: "2029-01-01T00:00"}, false},
		{"closing malformed", pollDraft{Question: "Q", Options: "A\nB", Closes: "tomorrow"}, false},
		{"closing huge", pollDraft{Question: "Q", Options: "A\nB", Closes: strings.Repeat("9", 4096)}, false},
		{"closing with zone", pollDraft{Question: "Q", Options: "A\nB", Closes: "2026-12-10T10:00Z"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poll, err := parsePoll(tc.draft, time.UTC, now)
			if (err == nil) != tc.ok {
				t.Fatalf("parsePoll(%+v) = %+v, %v", tc.draft, poll, err)
			}
		})
	}
}

func TestPollClosingTimeUsesTheMembersTimezone(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip("timezone data unavailable")
	}
	poll, err := parsePoll(pollDraft{Question: "Q", Options: "A\nB", Closes: "2026-12-10T09:00"}, tokyo, now)
	if err != nil || poll.ClosesAt != time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("closing time not read in the member's timezone: %+v %v", poll, err)
	}
}

func TestPollPercentsProperty(t *testing.T) {
	t.Parallel()
	if err := quick.Check(func(raw []uint8, multiple bool) bool {
		if len(raw) > maxPollChoices {
			raw = raw[:maxPollChoices]
		}
		counts := make([]int, len(raw))
		total := 0
		for i, v := range raw {
			counts[i] = int(v)
			total += int(v)
		}
		base := total
		if multiple && total > 0 {
			base = max(1, total/2) // Voters may choose several answers each.
			for i := range counts {
				counts[i] = min(counts[i], base)
			}
		}
		percents := pollPercents(counts, base, multiple)
		sum := 0
		for i, percent := range percents {
			if percent < 0 || percent > 100 || counts[i] == 0 && percent != 0 || counts[i] == base && base > 0 && percent != 100 {
				return false
			}
			for j := range counts {
				if counts[i] > counts[j] && percent < percents[j] {
					return false
				}
			}
			if multiple && base > 0 && percent != (counts[i]*200+base)/(2*base) {
				return false
			}
			sum += percent
		}
		if !multiple && total > 0 && sum != 100 {
			return false
		}
		return total > 0 || sum == 0
	}, nil); err != nil {
		t.Fatal(err)
	}
}

// Counts always equal the distinct voters for each answer, whatever order
// ballots arrive in and however often members change them.
func TestPollCountsMatchDistinctVotersProperty(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	voters := []*User{f.writer}
	for i := range 6 {
		voters = append(voters, boardWriter(t, f, fmt.Sprintf("member-%d", i)))
	}
	for _, multiple := range []bool{false, true} {
		id := pollTopic(t, f, f.writer.ID, pollSpec{Question: fmt.Sprintf("Property %t", multiple), Choices: []string{"A", "B", "C", "D"}, Multiple: multiple})
		random := rand.New(rand.NewPCG(1, uint64(id)))
		final := map[int64][]int{}
		for range 200 {
			voter := voters[random.IntN(len(voters))]
			choices := []int{random.IntN(4) + 1}
			if multiple {
				choices = nil
				for c := 1; c <= 4; c++ {
					if random.IntN(2) == 0 {
						choices = append(choices, c)
					}
				}
				if len(choices) == 0 {
					choices = []int{random.IntN(4) + 1}
				}
			}
			if err := s.votePoll(t.Context(), id, voter.ID, choices); err != nil {
				t.Fatal(err)
			}
			final[voter.ID] = choices
		}
		poll, err := s.poll(t.Context(), id, f.writer)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]int, 4)
		total := 0
		for _, choices := range final {
			for _, c := range choices {
				want[c-1]++
				total++
			}
		}
		sum := 0
		for i, choice := range poll.Choices {
			if choice.Votes != want[i] || len(choice.Voters) != want[i] {
				t.Fatalf("choice %d: votes=%d voters=%v want %d", i+1, choice.Votes, choice.Voters, want[i])
			}
			sum += choice.Percent
		}
		if poll.Voters != len(final) || poll.Total != total {
			t.Fatalf("poll voters=%d total=%d want %d, %d", poll.Voters, poll.Total, len(final), total)
		}
		if !multiple && sum != 100 {
			t.Fatalf("single choice percentages add up to %d", sum)
		}
	}
}

func TestComposeKeepsPollAndEventDraftsWhenRefused(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	compose := "/boards/" + strconv.FormatInt(f.boardID, 10) + "/new"
	form := url.Values{"title": {"Keep my draft"}, "body": {"Body"}, "audience": {"members"},
		"poll_question": {"Kept <question>"}, "poll_choices": {"Only one"}, "poll_multiple": {"1"},
		"event_place": {"The <garden>"}, "event_starts": {"2020-01-01T10:00"}}
	w := writer.post(compose, form)
	requireStatus(t, w, 422)
	body := w.Body.String()
	for _, want := range []string{`value="Kept &lt;question&gt;"`, "Only one</textarea>", `name="poll_multiple" value="1" checked`, `value="The &lt;garden&gt;"`, `value="2020-01-01T10:00"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("refused form lost %q", want)
		}
	}
	form.Set("poll_choices", "One\nTwo")
	w = writer.post(compose, form)
	requireStatus(t, w, 422)
	if !strings.Contains(w.Body.String(), "Choose when the event starts") {
		t.Fatal("past event start accepted")
	}
	duplicate := url.Values{"title": {"Twice"}, "body": {"Body"}, "audience": {"members"}, "event_place": {"A", "B"}}
	requireStatus(t, writer.post(compose, duplicate), 422)
	var topics int
	if err := f.app.store.db.QueryRow("SELECT count(*) FROM topics WHERE title IN ('Keep my draft','Twice')").Scan(&topics); err != nil || topics != 0 {
		t.Fatal("refused drafts were saved", topics, err)
	}
}
