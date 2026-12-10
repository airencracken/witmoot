// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// requirePostCounts checks every conversation's stored count against its
// posts.
func requirePostCounts(t *testing.T, s *Store) {
	t.Helper()
	var wrong int
	if err := s.db.QueryRow(`SELECT count(*) FROM topics t
		WHERE t.post_count != (SELECT count(*) FROM posts p WHERE p.topic_id = t.id)`).Scan(&wrong); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 {
		t.Fatalf("%d conversations hold the wrong post count", wrong)
	}
}

func TestTopicPostCountsFollowEveryChange(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	requirePostCounts(t, s)
	reply, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "A reply")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Another reply"); err != nil {
		t.Fatal(err)
	}
	requirePostCounts(t, s)
	// A removed post keeps its place and its number.
	if _, err := s.RemovePost(ctx, f.owner.ID, reply, 0, false); err != nil {
		t.Fatal(err)
	}
	requirePostCounts(t, s)
	topic, err := s.Topic(ctx, f.topicID, f.owner)
	if err != nil || topic.Replies != 2 {
		t.Fatalf("replies=%d err=%v, want 2", topic.Replies, err)
	}
	other, err := s.CreateTopic(ctx, 1, f.writer.ID, "Elsewhere", "Opening", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	// A post moved between conversations, as a repair by hand would, moves
	// its count too.
	if _, err := s.db.Exec("UPDATE posts SET topic_id=? WHERE id=?", other, reply); err != nil {
		t.Fatal(err)
	}
	requirePostCounts(t, s)
	// A post deleted outright, as account and board clean-up can, lowers
	// the count of the conversation that keeps going.
	last, _, err := s.Reply(ctx, other, f.writer.ID, "Short lived")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM posts WHERE id=?", last); err != nil {
		t.Fatal(err)
	}
	requirePostCounts(t, s)
	board, err := s.Board(ctx, f.boardID, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeBoard(ctx, f.owner.ID, f.boardID, board.Revision, "delete", board.Name); err != nil {
		t.Fatal(err)
	}
	requirePostCounts(t, s)
	if _, err := s.db.Exec("UPDATE topics SET post_count=-1 WHERE id=?", other); err == nil {
		t.Fatal("a negative post count was stored")
	}
}

// Property: any mix of replies, moves and deletions keeps the counts true.
func TestTopicPostCountsPropertyUnderRandomChanges(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	author := testMember(t, s, "writer")
	var topics []int64
	for i := range 4 {
		id, err := s.CreateTopic(ctx, 1, author, fmt.Sprintf("Conversation %d", i), "Opening", AudienceMembers)
		if err != nil {
			t.Fatal(err)
		}
		topics = append(topics, id)
	}
	random := rand.New(rand.NewPCG(7, 11))
	for step := range 300 {
		topic := topics[random.IntN(len(topics))]
		var err error
		switch random.IntN(3) {
		case 0:
			_, _, err = s.Reply(ctx, topic, author, fmt.Sprintf("Reply %d", step))
		case 1:
			_, err = s.db.Exec("UPDATE posts SET topic_id=? WHERE id=(SELECT max(id) FROM posts WHERE topic_id!=?)", topic, topic)
		default:
			_, err = s.db.Exec("DELETE FROM posts WHERE id=(SELECT max(id) FROM posts WHERE topic_id=?) AND id NOT IN (SELECT post_id FROM topic_polls UNION SELECT post_id FROM topic_events)", topic)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	requirePostCounts(t, s)
}

func TestPostCountMigrationFillsExistingConversations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range migrationFiles[:28] {
		migration, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(migration)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version=28;
		INSERT INTO users(id,username,password_hash,created_at) VALUES(10,'ada','hash',1);
		INSERT INTO topics(id,board_id,author_id,title,created_at,updated_at) VALUES(5,1,10,'Busy',1,1),(6,1,10,'Quiet',1,1);
		INSERT INTO posts(id,topic_id,author_id,body,created_at) VALUES(7,5,10,'One',1),(8,5,10,'Two',2),(9,5,10,'Three',3),(10,6,10,'Only',1)`); err != nil {
		t.Fatal(err)
	}
	closeTest(t, db)
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, s)
	requirePostCounts(t, s)
	var busy int
	if err := s.db.QueryRow("SELECT post_count FROM topics WHERE id=5").Scan(&busy); err != nil || busy != 3 {
		t.Fatalf("busy=%d err=%v, want 3", busy, err)
	}
}

// Property: the one-pass board summary agrees with counting every board
// separately, including each board's latest conversation when two share an
// activity time.
func TestBoardSummaryMatchesPerBoardCounts(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	random := rand.New(rand.NewPCG(3, 5))
	for i := range 30 {
		board := []int64{1, 2, f.boardID}[random.IntN(3)]
		author := f.writer.ID
		audience := AudienceMembers
		if board != f.boardID {
			audience = AudiencePublic
		}
		id, err := s.CreateTopic(ctx, board, author, fmt.Sprintf("Conversation %d", i), "Opening", audience)
		if err != nil {
			t.Fatal(err)
		}
		for range random.IntN(4) {
			if _, _, err := s.Reply(ctx, id, author, "Reply"); err != nil {
				t.Fatal(err)
			}
		}
		// Several conversations share one activity time.
		if _, err := s.db.Exec("UPDATE topics SET updated_at=? WHERE id=?", 1000+random.IntN(4), id); err != nil {
			t.Fatal(err)
		}
	}
	for _, reader := range []*User{nil, f.owner, f.writer, f.reader, f.outsider} {
		boards, err := s.Boards(ctx, reader)
		if err != nil {
			t.Fatal(err)
		}
		stats, err := s.Stats(ctx, reader)
		if err != nil {
			t.Fatal(err)
		}
		var topics, posts int
		for _, b := range boards {
			list, _, err := s.Topics(ctx, b.ID, "", 1000, 0, reader)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, topic := range list {
				count += topic.Replies + 1
			}
			if b.Topics != len(list) || b.Posts != count {
				t.Fatalf("board %d: %d conversations and %d posts, want %d and %d", b.ID, b.Topics, b.Posts, len(list), count)
			}
			if len(list) > 0 && (b.LastTopicID != list[0].ID || b.LastTitle != list[0].Title || b.LastAt != list[0].UpdatedAt) {
				t.Fatalf("board %d: latest %d, want %d", b.ID, b.LastTopicID, list[0].ID)
			}
			if len(list) == 0 && b.LastTopicID != 0 {
				t.Fatalf("empty board %d names conversation %d", b.ID, b.LastTopicID)
			}
			topics += b.Topics
			posts += b.Posts
		}
		if stats.Topics != topics || stats.Posts != posts {
			t.Fatalf("stats %+v disagree with board totals %d and %d", stats, topics, posts)
		}
	}
}

// The home page shows the same totals Stats reports, now that it adds them
// up from the board list.
func TestHomeTotalsMatchStats(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Hello"); err != nil {
		t.Fatal(err)
	}
	board, err := s.SaveBoard(ctx, f.owner.ID, Board{Name: "Old things", Category: "Past", Description: "Done"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, board, f.writer.ID, "An archived chat", "Still counted", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	b, err := s.Board(ctx, board, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeBoard(ctx, f.owner.ID, board, b.Revision, "archive", ""); err != nil {
		t.Fatal(err)
	}
	totals := regexp.MustCompile(`<dt>People</dt><dd>(\d+)</dd></div><div><dt>Conversations</dt><dd>(\d+)</dd></div><div><dt>Posts</dt><dd>(\d+)</dd>`)
	for _, reader := range []*User{f.owner, f.writer, f.outsider} {
		stats, err := s.Stats(ctx, reader)
		if err != nil {
			t.Fatal(err)
		}
		w := sessionClient(t, f.app, reader).request("GET", "/", nil, nil)
		requireStatus(t, w, http.StatusOK)
		match := totals.FindStringSubmatch(w.Body.String())
		if match == nil {
			t.Fatalf("home page shows no totals: %s", w.Body)
		}
		got := []string{match[1], match[2], match[3]}
		want := []string{strconv.Itoa(stats.Members), strconv.Itoa(stats.Topics), strconv.Itoa(stats.Posts)}
		if !slices.Equal(got, want) {
			t.Fatalf("home totals %v, Stats %v", got, want)
		}
	}
}

// Property: every page of a conversation, read through the index walk,
// matches the same slice of the whole conversation.
func TestConversationPagesMatchTheWholeConversation(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	author := testMember(t, s, "writer")
	reader := &User{ID: author, Role: "member"}
	topic, err := s.CreateTopic(ctx, 1, author, "A long one", "Opening", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 57 {
		if _, _, err := s.Reply(ctx, topic, author, fmt.Sprintf("Reply %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	all, more, err := s.Posts(ctx, topic, 1000, 0, reader)
	if err != nil || more || len(all) != 58 {
		t.Fatalf("whole conversation: %d posts more=%v err=%v", len(all), more, err)
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		limit, offset := 1+random.IntN(25), random.IntN(70)
		page, more, err := s.Posts(ctx, topic, limit, offset, reader)
		if err != nil {
			t.Fatal(err)
		}
		end := min(len(all), offset+limit)
		want := all[min(offset, len(all)):end]
		if len(page) != len(want) || more != (offset+limit < len(all)) {
			t.Fatalf("limit %d offset %d: %d posts more=%v, want %d", limit, offset, len(page), more, len(want))
		}
		for i := range page {
			if page[i].ID != want[i].ID || page[i].Number != want[i].Number {
				t.Fatalf("limit %d offset %d: post %d is %d (#%d), want %d (#%d)", limit, offset, i, page[i].ID, page[i].Number, want[i].ID, want[i].Number)
			}
		}
	}
	if page, _, err := s.Posts(ctx, topic, 20, 1000, reader); err != nil || len(page) != 0 {
		t.Fatalf("an offset past the end returned %d posts: %v", len(page), err)
	}
}

// The resume point skips removed posts and is numbered by its place in the
// conversation, removed posts included, in a conversation long enough that
// numbering every candidate would show.
func TestReadingProgressResumesAtNearestVisiblePostInLongConversation(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	owner := testMember(t, s, "owner")
	if _, err := s.db.Exec("UPDATE users SET role='owner' WHERE id=?", owner); err != nil {
		t.Fatal(err)
	}
	reader := &User{ID: testMember(t, s, "reader"), Role: "member"}
	topic, err := s.CreateTopic(ctx, 1, owner, "Long", "Opening", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<3000)
		INSERT INTO posts(topic_id,author_id,body,created_at) SELECT ?,?,'Reply '||x,x FROM seq`, topic, owner); err != nil {
		t.Fatal(err)
	}
	var target, before int64
	if err := s.db.QueryRow("SELECT id FROM posts WHERE topic_id=? ORDER BY id LIMIT 1 OFFSET 2000", topic).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT id FROM posts WHERE topic_id=? ORDER BY id LIMIT 1 OFFSET 1997", topic).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.saveReadingProgress(ctx, reader, topic, target); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE posts SET removed=1, body='This message was removed by a site owner.' WHERE topic_id=? AND id>? AND id<=?", topic, before, target); err != nil {
		t.Fatal(err)
	}
	post, err := s.readingProgress(ctx, reader, topic)
	if err != nil || post.ID != before || post.Number != 1998 || post.TopicID != topic {
		t.Fatalf("resume=%+v err=%v, want post %d numbered 1998", post, err, before)
	}
	if _, err := s.readingProgress(ctx, &User{ID: owner, Role: "owner"}, topic); err != sql.ErrNoRows {
		t.Fatalf("another member's position was used: %v", err)
	}
}

func TestScaleHelpersReadPlans(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		plan []string
		want []string
	}{
		{[]string{"SCAN CONSTANT ROW", "SCAN p USING INDEX posts_recent", "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)"}, []string{"p"}},
		{[]string{"SCAN TABLE posts AS p", "SCAN topics"}, []string{"p", "topics"}},
		{[]string{"SEARCH posts USING COVERING INDEX posts_topic (topic_id=?)"}, nil},
		{[]string{"SCAN"}, nil},
	} {
		if got := scannedTables(c.plan); !slices.Equal(got, c.want) {
			t.Errorf("scannedTables(%q)=%q, want %q", c.plan, got, c.want)
		}
	}
	s := testStore(t)
	plan := queryPlan(t, s.db, "SELECT id FROM posts WHERE topic_id=? ORDER BY id", 1)
	if scanned := scannedTables(plan); len(scanned) != 0 || !strings.Contains(strings.Join(plan, " "), "posts_topic") {
		t.Fatalf("an indexed lookup read as a scan: %q", plan)
	}
	if lines := scanLines([]string{"SCAN r", "SCAN CONSTANT ROW", "SCAN posts"}); lines != "SCAN posts" {
		t.Fatalf("scanLines=%q", lines)
	}
}

// Images for a whole page load in one query and land on the right posts;
// a removed post shows none, and a post listed twice gets its images once
// in each place.
func TestPageImagesLoadTogetherOnTheirPosts(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	author := testMember(t, s, "writer")
	image := func(name string) Attachment {
		return Attachment{Server: "https://images.example", RemoteID: name, Name: name, Rendition: "preview"}
	}
	topic, err := s.CreateTopic(ctx, 1, author, "Pictures", "Opening", AudienceMembers, image("first.png"), image("second.png"))
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := s.Reply(ctx, topic, author, "No pictures")
	if err != nil {
		t.Fatal(err)
	}
	third, _, err := s.Reply(ctx, topic, author, "One picture", image("third.png"))
	if err != nil {
		t.Fatal(err)
	}
	removed, _, err := s.Reply(ctx, topic, author, "Removed picture", image("gone.png"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE posts SET removed=1, body='This message was removed by a site owner.' WHERE id=?", removed); err != nil {
		t.Fatal(err)
	}
	var opening int64
	if err := s.db.QueryRow("SELECT min(id) FROM posts WHERE topic_id=?", topic).Scan(&opening); err != nil {
		t.Fatal(err)
	}
	posts := []Post{{ID: third}, {ID: opening}, {ID: plain}, {ID: removed}, {ID: third}}
	if err := s.PostImages(ctx, posts); err != nil {
		t.Fatal(err)
	}
	names := func(p Post) string {
		var out []string
		for _, img := range p.Images {
			out = append(out, img.Name)
		}
		return strings.Join(out, ",")
	}
	got := []string{names(posts[0]), names(posts[1]), names(posts[2]), names(posts[3]), names(posts[4])}
	want := []string{"third.png", "first.png,second.png", "", "", "third.png"}
	if !slices.Equal(got, want) {
		t.Fatalf("images %q, want %q", got, want)
	}
	if err := s.PostImages(ctx, nil); err != nil {
		t.Fatal(err)
	}
}

// Recent stops at recentPageLimit pages: the last page says so and offers
// no next page, and a deeper page is refused before it reaches the database.
func TestRecentStopsAtItsPageLimit(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	if _, err := s.db.Exec(`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?)
		INSERT INTO posts(topic_id,author_id,body,created_at) SELECT ?,?,'Reply '||x,x FROM seq`,
		recentPageLimit*pageSize+5, f.topicID, f.writer.ID); err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, f.app, f.reader)
	last := c.request("GET", fmt.Sprintf("/recent?page=%d", recentPageLimit), nil, nil)
	requireStatus(t, last, http.StatusOK)
	body := last.Body.String()
	if !strings.Contains(body, "Recent goes back 100 pages. Older posts are on their boards.") ||
		strings.Contains(body, fmt.Sprintf("page=%d", recentPageLimit+1)) || !strings.Contains(body, fmt.Sprintf("page=%d", recentPageLimit-1)) {
		t.Fatalf("the last Recent page did not stop: %s", body)
	}
	earlier := c.request("GET", fmt.Sprintf("/recent?page=%d", recentPageLimit-1), nil, nil)
	if strings.Contains(earlier.Body.String(), "Recent goes back") || !strings.Contains(earlier.Body.String(), fmt.Sprintf("page=%d", recentPageLimit)) {
		t.Fatal("a page before the limit lost its next link or showed the limit notice")
	}
	requireStatus(t, c.request("GET", fmt.Sprintf("/recent?page=%d", recentPageLimit+1), nil, nil), http.StatusBadRequest)
}
