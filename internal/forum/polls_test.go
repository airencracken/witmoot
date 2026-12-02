// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
)

func TestTopicPollAuthorizationAndVotes(t *testing.T) {
	f := privateBoardFixture(t)
	writer := sessionClient(t, f.app, f.writer)
	reader := sessionClient(t, f.app, f.reader)
	outsider := sessionClient(t, f.app, f.outsider)
	compose := "/boards/" + strconv.FormatInt(f.boardID, 10) + "/new"
	post := url.Values{
		"title": {"Where to meet?"}, "body": {"Choose a venue."}, "audience": {"members"},
		"poll_question": {"Where should we meet <this week>?"}, "poll_choices": {"Library\nPark"},
	}
	invalid := url.Values{"title": post["title"], "body": post["body"], "audience": post["audience"], "poll_question": post["poll_question"], "poll_choices": {"Park\npark"}}
	requireStatus(t, writer.post(compose, invalid), 422)
	start := writer.post(compose, post)
	requireStatus(t, start, 303)
	path := start.Header().Get("Location")
	if !strings.HasPrefix(path, "/topics/") {
		t.Fatalf("poll creation redirected to %q", path)
	}
	readPage := writer.request("GET", path, nil, nil)
	requireStatus(t, readPage, 200)
	if !strings.Contains(readPage.Body.String(), "Where should we meet &lt;this week&gt;?") ||
		!strings.Contains(readPage.Body.String(), "Save vote") {
		t.Fatal("poll missing or rendered unescaped")
	}
	requireStatus(t, outsider.request("GET", path, nil, nil), 404)
	requireStatus(t, outsider.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 404)
	requireStatus(t, reader.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 403)
	requireStatus(t, writer.request("POST", path+"/poll/vote", url.Values{"choice": {"1"}}, nil), 403)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1", "2"}}), 400)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"8"}}), 404)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 303)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"2"}}), 303)
	id, err := strconv.ParseInt(strings.TrimPrefix(path, "/topics/"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	poll, err := f.app.store.poll(t.Context(), id, f.writer)
	if err != nil || poll == nil || poll.Total != 1 || poll.Choices[0].Votes != 0 || !poll.Choices[1].Selected {
		t.Fatalf("changing a vote created another ballot: %+v, %v", poll, err)
	}
	owner := sessionClient(t, f.app, f.owner)
	requireStatus(t, owner.post(path+"/poll/close", nil), 303)
	requireStatus(t, writer.post(path+"/poll/vote", url.Values{"choice": {"1"}}), 409)
	if guestPoll, err := f.app.store.poll(t.Context(), id, f.outsider); err != nil || guestPoll != nil {
		t.Fatal("private poll was accessible through the store", err)
	}
}

func TestTopicPollCreationIsAtomic(t *testing.T) {
	f := privateBoardFixture(t)
	s := f.app.store
	spec, err := parsePoll(pollDraft{"Valid question", "One\nTwo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_second_choice BEFORE INSERT ON poll_choices WHEN NEW.position=2
BEGIN SELECT RAISE(ABORT,'fixture'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createTopic(t.Context(), f.boardID, f.writer.ID, "Rolled back", "Opening post", AudienceMembers, spec, nil); err == nil {
		t.Fatal("saved a topic with a partial poll")
	}
	var topics, polls int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM topics WHERE title='Rolled back'),(SELECT count(*) FROM topic_polls)").Scan(&topics, &polls); err != nil || topics != 0 || polls != 0 {
		t.Fatal("failed poll left a partial conversation", topics, polls, err)
	}
	if err := s.changePoll(t.Context(), f.topicID, f.writer.ID, 1, false); err == nil || errors.Is(err, errPollClosed) {
		t.Fatal("voted on a normal conversation", err)
	}
}

func TestPollDraftParsingProperty(t *testing.T) {
	if err := quick.Check(func(question, options string) bool {
		poll, err := parsePoll(pollDraft{question, options})
		if err != nil || poll == nil {
			return true
		}
		for _, line := range poll.Choices {
			if !validPollLine(line, 120) || strings.TrimSpace(line) != line {
				return false
			}
		}
		return len(poll.Choices) >= 2 && len(poll.Choices) <= 8 && validPollLine(poll.Question, 160)
	}, nil); err != nil {
		t.Fatal(err)
	}
}
