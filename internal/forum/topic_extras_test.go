// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// extrasTopic starts a conversation with both a poll and an event.
func extrasTopic(t *testing.T, f accessFixture, author int64) int64 {
	t.Helper()
	id, err := f.app.store.createTopic(t.Context(), f.boardID, author, "Saturday plans", "Opening post", AudienceMembers, topicExtras{
		Poll:  &pollSpec{Question: "What shall we eat?", Choices: []string{"Pasta", "Curry <hot>"}},
		Event: &eventSpec{StartsAt: time.Now().Add(72 * time.Hour).Unix(), Place: "Freya's <flat>"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func extrasCount(t *testing.T, db *sql.DB, topic int64) (polls, choices, votes, events, answers int) {
	t.Helper()
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM topic_polls WHERE topic_id=?),(SELECT count(*) FROM poll_choices WHERE topic_id=?),
		(SELECT count(*) FROM poll_votes WHERE topic_id=?),(SELECT count(*) FROM topic_events WHERE topic_id=?),
		(SELECT count(*) FROM event_responses WHERE topic_id=?)`, topic, topic, topic, topic, topic).Scan(&polls, &choices, &votes, &events, &answers); err != nil {
		t.Fatal(err)
	}
	return
}

func TestTopicExtrasRoutesExist(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	id := extrasTopic(t, f, f.writer.ID)
	writer := sessionClient(t, f.app, f.writer)
	hx := map[string]string{"HX-Request": "true"}
	for _, tc := range []struct {
		method, path string
		form         url.Values
		headers      map[string]string
		want         int
	}{
		{"POST", "/topics/%d/poll/vote", url.Values{"choice": {"1"}}, nil, 303},
		{"GET", "/topics/%d/poll/results", nil, hx, 200},
		{"POST", "/topics/%d/event/respond", url.Values{"answer": {"yes"}}, nil, 303},
		{"GET", "/topics/%d/event/responses", nil, hx, 200},
		{"POST", "/topics/%d/poll/close", url.Values{}, nil, 303},
		{"GET", "/topics/%d/poll/vote", nil, nil, 405},
		{"GET", "/topics/%d/event/respond", nil, nil, 405},
		{"GET", "/topics/%d/poll/close", nil, nil, 405},
	} {
		path := fmt.Sprintf(tc.path, id)
		var got int
		if tc.method == "POST" {
			got = writer.post(path, tc.form).Code
		} else {
			got = writer.request(tc.method, path, nil, tc.headers).Code
		}
		if got != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, path, got, tc.want)
		}
	}
}

func TestDeletingABoardRemovesPollAndEventData(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	id := extrasTopic(t, f, f.writer.ID)
	if err := s.votePoll(t.Context(), id, f.writer.ID, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(t.Context(), id, f.writer.ID, "yes", 2); err != nil {
		t.Fatal(err)
	}
	board, err := s.Board(t.Context(), f.boardID, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeBoard(t.Context(), f.owner.ID, f.boardID, board.Revision, "delete", board.Name); err != nil {
		t.Fatal(err)
	}
	if p, c, v, e, a := extrasCount(t, s.db, id); p+c+v+e+a != 0 {
		t.Fatalf("deleted board left poll or event rows: %d %d %d %d %d", p, c, v, e, a)
	}
}

func TestAccountDeletionForgetsVotesAnswersAndStartedExtras(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	voter := boardWriter(t, f, "voter")
	started := extrasTopic(t, f, f.writer.ID)
	other := extrasTopic(t, f, voter.ID)
	for _, topic := range []int64{started, other} {
		for _, member := range []*User{f.writer, voter} {
			if err := s.votePoll(t.Context(), topic, member.ID, []int{2}); err != nil {
				t.Fatal(err)
			}
			if err := s.respondToEvent(t.Context(), topic, member.ID, "yes", 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.DeleteAccount(t.Context(), f.writer.ID, "writer", "test-hash"); err != nil {
		t.Fatal(err)
	}
	if p, c, v, e, a := extrasCount(t, s.db, started); p+c+v+e+a != 0 {
		t.Fatalf("the deleted member's poll and event survived: %d %d %d %d %d", p, c, v, e, a)
	}
	var leftover int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM poll_votes WHERE user_id=?)+(SELECT count(*) FROM event_responses WHERE user_id=?)", f.writer.ID, f.writer.ID).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("the deleted member's votes or answers are still stored: %d %v", leftover, err)
	}
	poll, err := s.poll(t.Context(), other, voter)
	if err != nil || poll == nil || poll.Total != 1 || poll.Choices[1].VoterList() != "voter" {
		t.Fatalf("the deleted member's vote survived: %+v %v", poll, err)
	}
	event, err := s.event(t.Context(), other, voter)
	if err != nil || event == nil || event.Coming != 2 || event.Names(event.Yes) != "voter (+1)" {
		t.Fatalf("the deleted member's answer survived: %+v %v", event, err)
	}
}

// Upgrading from schema 27 keeps existing polls and votes, and adds the
// multiple choice, closing time and event storage.
func TestPollAndEventMigrationKeepsExistingVotes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "schema-27.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range migrationFiles[:27] {
		body, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(body) + fmt.Sprintf("; PRAGMA user_version=%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=ON;
		INSERT INTO users(id,username,password_hash,role,created_at) VALUES(10,'ada','hash','member',1),(11,'bob','hash','member',1);
		INSERT INTO topics(id,board_id,author_id,title,created_at,updated_at,audience) VALUES(5,1,10,'Old poll',1,1,'members');
		INSERT INTO posts(id,topic_id,author_id,body,created_at) VALUES(7,5,10,'Vote please',1);
		INSERT INTO topic_polls(topic_id,post_id,question,closed) VALUES(5,7,'Old question',0);
		INSERT INTO poll_choices VALUES(5,1,'First'),(5,2,'Second'),(5,8,'Eighth');
		INSERT INTO poll_votes VALUES(5,10,2),(5,11,8)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, s)
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrationFiles) {
		t.Fatalf("schema=%d err=%v", version, err)
	}
	poll, err := s.poll(t.Context(), 5, &User{ID: 10, Role: "member"})
	if err != nil || poll == nil || poll.Multiple || poll.ClosesAt != 0 || poll.Total != 2 || poll.Choices[1].VoterList() != "ada" || poll.Choices[2].VoterList() != "bob" || !poll.Choices[1].Selected {
		t.Fatalf("migration lost votes: %+v %v", poll, err)
	}
	if _, err := s.db.Exec("INSERT INTO poll_votes VALUES(5,10,1)"); err == nil {
		t.Fatal("migrated single choice poll accepted a second ballot")
	}
	if _, err := s.db.Exec("INSERT INTO poll_choices VALUES(5,10,'Tenth')"); err != nil {
		t.Fatal("migrated poll refused a tenth choice", err)
	}
	var violations int
	if err := s.db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil || violations != 0 {
		t.Fatalf("foreign key violations after migration: %d %v", violations, err)
	}
	for _, name := range []string{"topic_events", "event_responses"} {
		if !tableExists(t, s.db, name) {
			t.Fatalf("migration did not create %s", name)
		}
	}
	for _, name := range []string{"previous_poll_votes", "previous_poll_choices"} {
		if tableExists(t, s.db, name) {
			t.Fatalf("migration left %s behind", name)
		}
	}
	var triggers int
	if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name IN ('forget_deleted_member_polls','remove_poll_with_opening_post','single_choice_poll_votes')").Scan(&triggers); err != nil || triggers != 3 {
		t.Fatalf("missing poll triggers: %d %v", triggers, err)
	}
}

func readArchive(t *testing.T, client *testClient, path string) (exportManifest, string, []byte) {
	t.Helper()
	w := client.request("GET", path, nil, nil)
	requireStatus(t, w, 200)
	raw := w.Body.Bytes()
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var manifest exportManifest
	var page string
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		closeTest(t, reader)
		if err != nil {
			t.Fatal(err)
		}
		switch file.Name {
		case "manifest.json":
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
		case "archive.html":
			page = string(data)
		}
	}
	return manifest, page, raw
}

func TestExportsIncludePollsAndEventsWithTheRightScope(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	voter := boardWriter(t, f, "voter")
	id := extrasTopic(t, f, f.writer.ID)
	if err := s.votePoll(t.Context(), id, f.writer.ID, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.votePoll(t.Context(), id, voter.ID, []int{2}); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(t.Context(), id, f.writer.ID, "maybe", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.respondToEvent(t.Context(), id, voter.ID, "yes", 3); err != nil {
		t.Fatal(err)
	}

	manifest, page, _ := readArchive(t, sessionClient(t, f.app, f.writer), "/account/export")
	if len(manifest.Polls) != 1 || len(manifest.Events) != 1 {
		t.Fatalf("member archive missing poll or event: %+v", manifest)
	}
	poll, event := manifest.Polls[0], manifest.Events[0]
	if poll.Question != "What shall we eat?" || len(poll.Choices) != 2 || len(poll.Votes) != 1 || poll.Votes[0].Member != "writer" || poll.Votes[0].Choice != 1 || poll.Choices[1].Votes != 0 {
		t.Fatalf("member archive poll carries other people's votes: %+v", poll)
	}
	if event.Place != "Freya's <flat>" || event.StartsAt == "" || len(event.Responses) != 1 || event.Responses[0].Answer != "maybe" {
		t.Fatalf("member archive event carries other people's answers: %+v", event)
	}
	if strings.Contains(page, "voter") || !strings.Contains(page, "Curry &lt;hot&gt;") || !strings.Contains(page, "Freya&#39;s &lt;flat&gt;") {
		t.Fatal("member archive page leaked another member's ballot or rendered unescaped")
	}

	manifest, page, raw := readArchive(t, sessionClient(t, f.app, f.owner), "/community/export")
	if len(manifest.Polls) != 1 || len(manifest.Polls[0].Votes) != 2 || manifest.Polls[0].Choices[1].Votes != 1 ||
		len(manifest.Events) != 1 || len(manifest.Events[0].Responses) != 2 {
		t.Fatalf("community archive lacks every ballot: %+v %+v", manifest.Polls, manifest.Events)
	}
	if !strings.Contains(page, "voter: Yes (+3)") || !strings.Contains(page, "writer chose answer 1") {
		t.Fatal("community archive page lacks the answers")
	}
	if bytes.Contains(raw, []byte("test-hash")) {
		t.Fatal("community archive exported a password hash")
	}

	// Losing access keeps the voter's own ballot but withholds the poll.
	if _, err := s.db.Exec("DELETE FROM board_members WHERE user_id=?", voter.ID); err != nil {
		t.Fatal(err)
	}
	manifest, page, _ = readArchive(t, sessionClient(t, f.app, voter), "/account/export")
	if len(manifest.Polls) != 1 || manifest.Polls[0].Question != "" || manifest.Polls[0].TopicTitle != "" || len(manifest.Polls[0].Choices) != 0 || len(manifest.Polls[0].Votes) != 1 {
		t.Fatalf("archive kept a poll the member can no longer read: %+v", manifest.Polls)
	}
	if len(manifest.Events) != 1 || manifest.Events[0].Place != "" || manifest.Events[0].StartsAt != "" || manifest.Events[0].Responses[0].Guests != 3 {
		t.Fatalf("archive kept an event the member can no longer read: %+v", manifest.Events)
	}
	if strings.Contains(page, "What shall we eat") || strings.Contains(page, "flat") {
		t.Fatal("archive page shows an unreadable poll or event")
	}
}
