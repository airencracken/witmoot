// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The scale fixture is a busy community: 200 boards, 20,000 conversations,
// 300,000 posts and 100 members whose access comes from a mix of open boards,
// group grants and individual overrides. Conversation 1 is a long one with
// 20,000 posts. Build it with:
//
//	WITMOOT_SCALE_TEST=1 go test -run '^TestScale' -v ./internal/forum
//
// Set WITMOOT_SCALE_DB to a file path to keep the built database between runs.
const (
	scaleBoards        = 200
	scaleTopics        = 20000
	scalePosts         = 300000
	scaleMembers       = 100
	scaleLongTopic     = 1
	scaleLongTopicSize = 20000
)

func scaleEnabled(t *testing.T) {
	t.Helper()
	if os.Getenv("WITMOOT_SCALE_TEST") == "" {
		t.Skip("set WITMOOT_SCALE_TEST=1 to build the scale fixture")
	}
}

// scaleStore opens the scale database, building it once if needed.
func scaleStore(t *testing.T) *Store {
	t.Helper()
	path := os.Getenv("WITMOOT_SCALE_DB")
	if path == "" {
		path = filepath.Join(t.TempDir(), "scale.db")
	}
	_, statErr := os.Stat(path)
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if statErr == nil {
		var posts int
		if err := s.db.QueryRow("SELECT count(*) FROM posts").Scan(&posts); err != nil {
			t.Fatal(err)
		}
		if posts == scalePosts {
			return s
		}
		t.Fatalf("%s holds %d posts, not the scale fixture; remove it", path, posts)
	}
	started := time.Now()
	if err := buildScaleFixture(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	t.Logf("built the scale fixture in %s", time.Since(started).Round(time.Millisecond))
	return s
}

// buildScaleFixture fills a freshly migrated store. Member 1 is the owner;
// every 33rd member is suspended. Odd boards are restricted, every 20th board
// is archived, and access to restricted boards comes from two group grants
// per board plus individual overrides, some of which deny access outright.
func buildScaleFixture(ctx context.Context, s *Store) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	statements := []string{
		`DELETE FROM boards`,
		`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?1)
		 INSERT INTO users(id,username,password_hash,role,created_at,timezone,suspended)
		 SELECT x,'member'||x,'hash',CASE WHEN x=1 THEN 'owner' ELSE 'member' END,1000,
		 CASE x%3 WHEN 0 THEN 'UTC' WHEN 1 THEN 'Europe/London' ELSE 'America/New_York' END,x>1 AND x%33=0 FROM seq`,
		`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<12)
		 INSERT INTO user_groups(id,name) SELECT x,'Group '||x FROM seq`,
		`INSERT INTO group_members(group_id,user_id) SELECT DISTINCT g,id FROM (
		 SELECT id,(id%12)+1 AS g FROM users WHERE id>1 UNION SELECT id,(id*7%12)+1 FROM users WHERE id>1 AND id%4=0)`,
		`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?2)
		 INSERT INTO boards(id,category,name,description,position,restricted,archived)
		 SELECT x,'Category '||(x%10),'Board '||x,'A board for the scale test',x,x%2,x%20=0 FROM seq`,
		`INSERT INTO board_groups(board_id,group_id,access) SELECT id,(id%12)+1,'write' FROM boards WHERE restricted=1
		 UNION ALL SELECT id,((id+5)%12)+1,'read' FROM boards WHERE restricted=1`,
		`INSERT INTO board_members(board_id,user_id,access) SELECT b.id,u.id,CASE WHEN (b.id+u.id)%2=0 THEN 'none' ELSE 'read' END
		 FROM boards b JOIN users u ON u.id>1 WHERE b.restricted=1 AND (b.id*u.id)%41=0`,
		`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?3)
		 INSERT INTO topics(id,board_id,author_id,title,created_at,updated_at,audience)
		 SELECT x,CASE WHEN x=1 THEN 2 ELSE ((x*7919)%?2)+1 END,((x*31)%?1)+1,'Conversation number '||x,1000000+x,1000000+x,
		 CASE WHEN x%50=0 THEN 'owners' WHEN x%10=0 THEN 'public' ELSE 'members' END FROM seq`,
		// Every fourteenth post goes to the long conversation; the rest spread
		// over the others. Posts are written in time order, as they would be.
		`WITH RECURSIVE seq(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x<?4)
		 INSERT INTO posts(id,topic_id,author_id,body,created_at,edited_at,removed)
		 SELECT x,CASE WHEN x<=?3 THEN x WHEN x%14=0 THEN ?5 ELSE 2+((x*7)%(?3-1)) END,
		 ((x*17)%?1)+1,
		 CASE WHEN x>?3 AND x%97=0 THEN 'This message was removed by a site owner.' ELSE
		 'Post '||x||' says hello to everyone'||CASE WHEN x%1000=0 THEN ' with a rare needle' ELSE '' END||' and talks about the weather and the garden.' END,
		 2000000+x*10,CASE WHEN x%13=0 THEN 2000000+x*10+60 ELSE 0 END,x>?3 AND x%97=0 FROM seq`,
		`UPDATE topics SET updated_at=(SELECT max(created_at) FROM posts WHERE topic_id=topics.id)`,
		// Each member has read about a tenth of the conversations, up to a
		// point, so later replies are unread.
		`INSERT INTO reading_progress(user_id,topic_id,post_id)
		 SELECT u.id,t.id,(SELECT max(p.id) FROM posts p WHERE p.topic_id=t.id AND p.id<=?4*9/10)
		 FROM users u JOIN topics t ON (t.id*u.id)%10=0 OR t.id=?5`,
		// Every fiftieth post mentions a member, so each has about sixty.
		`INSERT INTO mentions(post_id,user_id,topic_id,created_at,read_at)
		 SELECT id,(id/50%?1)+1,topic_id,created_at,CASE WHEN id%3=0 THEN created_at END FROM posts WHERE id%50=0 AND removed=0`,
		`INSERT INTO reading_bookmarks(user_id,topic_id,post_id,saved_at)
		 SELECT u.id,t.id,(SELECT min(p.id) FROM posts p WHERE p.topic_id=t.id),1
		 FROM users u JOIN topics t ON (t.id+u.id)%400=0`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement, scaleMembers, scaleBoards, scaleTopics, scalePosts, scaleLongTopic); err != nil {
			return fmt.Errorf("%w in %s", err, statement)
		}
	}
	var long int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM posts WHERE topic_id=?", scaleLongTopic).Scan(&long); err != nil {
		return err
	}
	if long != scaleLongTopicSize+1 {
		return fmt.Errorf("the long conversation has %d posts", long)
	}
	return tx.Commit()
}

// scaleReader is a member with group and individual grants.
func scaleReader(t *testing.T, s *Store, id int64) *User {
	t.Helper()
	u, err := s.UserByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return &u
}

// queryPlan returns the EXPLAIN QUERY PLAN detail lines.
func queryPlan(t testing.TB, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer closeRows(rows)
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// scannedTables names the tables a plan reads in full, by the alias the
// query gives them. Walking a whole covering index counts as a scan.
func scannedTables(plan []string) []string {
	var scanned []string
	for _, line := range plan {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "SCAN" {
			continue
		}
		fields = fields[1:]
		if fields[0] == "TABLE" && len(fields) > 1 {
			fields = fields[1:]
		}
		name := fields[0]
		if len(fields) > 2 && fields[1] == "AS" {
			name = fields[2]
		}
		// Materialized CTEs and constant rows are small by construction.
		if strings.HasPrefix(name, "CONSTANT") {
			continue
		}
		scanned = append(scanned, name)
	}
	return scanned
}

type scaleTiming struct {
	median, slowest time.Duration
}

func timeScale(t *testing.T, runs int, fn func() error) scaleTiming {
	t.Helper()
	if err := fn(); err != nil { // warm the page cache
		t.Fatal(err)
	}
	var samples []time.Duration
	for range runs {
		started := time.Now()
		if err := fn(); err != nil {
			t.Fatal(err)
		}
		samples = append(samples, time.Since(started))
	}
	slices.Sort(samples)
	return scaleTiming{median: samples[len(samples)/2], slowest: samples[len(samples)-1]}
}

// largeTables are those whose full scan grows with the community.
var largeTables = map[string]bool{"mentions": true, "m": true, "posts": true, "p": true, "earlier": true, "later": true, "prior": true, "topics": true, "reading_progress": true, "reading_bookmarks": true}

func TestScaleQueryPlansAndLatency(t *testing.T) {
	scaleEnabled(t)
	s := scaleStore(t)
	ctx := context.Background()
	member := scaleReader(t, s, 7)
	owner := scaleReader(t, s, 1)
	middle := scaleLongTopicSize / 2
	last := (scaleLongTopicSize + 1) / pageSize * pageSize
	var weekEnd int64
	if err := s.db.QueryRow("SELECT max(created_at) FROM posts").Scan(&weekEnd); err != nil {
		t.Fatal(err)
	}
	weekStart := weekEnd - int64(digestWindow/time.Second)
	// digestRun times one digest query for a reader.
	digestRun := func(query string, args func(*User) []any) func(*User) error {
		return func(u *User) error {
			rows, err := s.db.QueryContext(ctx, query, append(readerArgs(u), args(u)...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
			}
			return errors.Join(rows.Err(), rows.Close())
		}
	}
	cases := []struct {
		name  string
		query string
		args  []any
		run   func(*User) error
		// fullScan names a large table this query is allowed to read in full,
		// with the reason.
		fullScan string
		// unbudgeted cases are measured for the report but no route can
		// reach them.
		unbudgeted bool
	}{
		{name: "home boards", query: boardsQuery, args: readerArgs(member), run: func(u *User) error { _, err := s.Boards(ctx, u); return err }},
		{name: "home stats", query: statsQuery, args: readerArgs(member), run: func(u *User) error { _, err := s.Stats(ctx, u); return err }},
		{name: "recent first page", query: recentPostsQuery, args: append(readerArgs(member), pageSize+1, 0), fullScan: "walks posts newest first in posts_recent and stops after a page of readable posts", run: func(u *User) error { _, _, err := s.RecentPosts(ctx, pageSize, 0, u); return err }},
		{name: "recent page 100", query: recentPostsQuery, args: append(readerArgs(member), pageSize+1, 99*pageSize), fullScan: "walks posts newest first in posts_recent and stops after the requested page", run: func(u *User) error { _, _, err := s.RecentPosts(ctx, pageSize, 99*pageSize, u); return err }},
		{name: "recent page 14000", unbudgeted: true, query: recentPostsQuery, args: append(readerArgs(member), pageSize+1, 13999*pageSize), run: func(u *User) error { _, _, err := s.RecentPosts(ctx, pageSize, 13999*pageSize, u); return err },
			fullScan: "measures what a deep offset would cost; the web view stops at recentPageLimit"},
		{name: "unread replies", query: unreadQuery, args: append(readerArgs(member), member.ID, member.ID, member.ID, pageSize+1, 0), run: func(u *User) error { _, _, err := s.unreadConversations(ctx, u, pageSize, 0); return err }},
		{name: "mentions inbox", query: mentionsQuery, args: append(readerArgs(member), member.ID, pageSize+1, 0), run: func(u *User) error { _, _, err := s.mentions(ctx, u, pageSize, 0); return err }},
		// The fixture's last week holds about 60,000 posts: a busy week.
		{name: "digest mentions", query: digestMentionsQuery, args: append(readerArgs(member), member.ID, weekStart, weekEnd, digestItems), run: digestRun(digestMentionsQuery, func(u *User) []any { return []any{u.ID, weekStart, weekEnd, digestItems} })},
		{name: "digest new conversations", query: digestStartedQuery, args: append(readerArgs(member), weekStart, weekEnd, member.ID, digestItems), run: digestRun(digestStartedQuery, func(u *User) []any { return []any{weekStart, weekEnd, u.ID, digestItems} })},
		{name: "digest replies", query: digestRepliesQuery, args: append(readerArgs(member), weekStart, weekEnd, member.ID, digestItems), run: digestRun(digestRepliesQuery, func(u *User) []any { return []any{weekStart, weekEnd, u.ID, digestItems} })},
		{name: "digest polls", query: digestPollsQuery, args: append(readerArgs(member), member.ID, weekEnd, weekEnd+int64(digestPollWindow/time.Second), digestItems), run: digestRun(digestPollsQuery, func(u *User) []any {
			return []any{u.ID, weekEnd, weekEnd + int64(digestPollWindow/time.Second), digestItems}
		})},
		{name: "API unread totals", query: unreadTotalsQuery, args: append(readerArgs(member), member.ID, member.ID, member.ID), run: func(u *User) error { _, _, err := s.unreadTotals(ctx, u); return err }},
		{name: "API unread mentions", query: unreadMentionListQuery, args: append(readerArgs(member), member.ID, pageSize+1, 0), run: func(u *User) error { _, _, err := s.unreadMentionList(ctx, u, pageSize, 0); return err }},
		{name: "unread mentions count", query: unreadMentionsQuery, args: append(readerArgs(member), member.ID), run: func(u *User) error { _, err := s.unreadMentions(ctx, u); return err }},
		{name: "long conversation first page", query: postsQuery, args: append(readerArgs(member), scaleLongTopic, scaleLongTopic, 0, pageSize+1), run: func(u *User) error { _, _, err := s.Posts(ctx, scaleLongTopic, pageSize, 0, u); return err }},
		{name: "long conversation middle page", query: postsQuery, args: append(readerArgs(member), scaleLongTopic, scaleLongTopic, middle, pageSize+1), run: func(u *User) error { _, _, err := s.Posts(ctx, scaleLongTopic, pageSize, middle, u); return err }},
		{name: "long conversation last page", query: postsQuery, args: append(readerArgs(member), scaleLongTopic, scaleLongTopic, last, pageSize+1), run: func(u *User) error { _, _, err := s.Posts(ctx, scaleLongTopic, pageSize, last, u); return err }},
		{name: "long conversation heading", query: topicSelect + " WHERE t.id = ?", args: append(readerArgs(member), scaleLongTopic), run: func(u *User) error { _, err := s.Topic(ctx, scaleLongTopic, u); return err }},
		{name: "jump to latest", query: latestPostQuery, args: append(readerArgs(member), scaleLongTopic), run: func(u *User) error { _, err := s.latestTopicPost(ctx, scaleLongTopic, u); return err }},
		{name: "find in conversation", query: threadMatchesQuery, args: append(readerArgs(member), "needle", scaleLongTopic, pageSize+1, 0), run: func(u *User) error {
			_, _, err := s.threadMatches(ctx, u, scaleLongTopic, "needle", pageSize, 0)
			return err
		},
			fullScan: "find in conversation reads every post of one conversation, never other conversations"},
		{name: "board first page", query: first(topicsQuery(2, "", pageSize, 0, member)), args: second(topicsQuery(2, "", pageSize, 0, member)), run: func(u *User) error { _, _, err := s.Topics(ctx, 2, "", pageSize, 0, u); return err }},
		{name: "board page 4", query: first(topicsQuery(2, "", pageSize, 3*pageSize, member)), args: second(topicsQuery(2, "", pageSize, 3*pageSize, member)), run: func(u *User) error { _, _, err := s.Topics(ctx, 2, "", pageSize, 3*pageSize, u); return err }},
		{name: "search", query: first(topicsQuery(0, "needle", pageSize, 0, member)), args: second(topicsQuery(0, "needle", pageSize, 0, member)), run: func(u *User) error { _, _, err := s.Topics(ctx, 0, "needle", pageSize, 0, u); return err },
			fullScan: "substring search over post text has no index; it stops after a page of matches"},
		{name: "search without a match", query: first(topicsQuery(0, "zzqx", pageSize, 0, member)), args: second(topicsQuery(0, "zzqx", pageSize, 0, member)), run: func(u *User) error { _, _, err := s.Topics(ctx, 0, "zzqx", pageSize, 0, u); return err },
			fullScan: "substring search over post text has no index; a search with no match reads every readable post"},
		{name: "reading position read", query: readingProgressQuery, args: append(readerArgs(member), member.ID, scaleLongTopic), run: func(u *User) error {
			_, err := s.readingProgress(ctx, u, scaleLongTopic)
			return err
		}},
		{name: "reading position update", query: saveReadingProgressQuery, args: append(readerArgs(member), member.ID, scaleLongTopic, 299950), run: func(u *User) error {
			return s.saveReadingProgress(ctx, u, scaleLongTopic, 299950)
		}},
	}
	budget := 250 * time.Millisecond
	if raw := os.Getenv("WITMOOT_SCALE_BUDGET"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			t.Fatal(err)
		}
		budget = parsed
	}
	out := io.Writer(io.Discard)
	if testing.Verbose() {
		out = os.Stdout
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan := queryPlan(t, s.db, c.query, c.args...)
			for _, table := range scannedTables(plan) {
				if largeTables[table] && c.fullScan == "" {
					t.Errorf("%s reads every row of %s: %s", c.name, table, scanLines(plan))
				}
			}
			for _, reader := range []*User{member, owner} {
				timing := timeScale(t, 5, func() error { return c.run(reader) })
				if _, err := fmt.Fprintf(out, "SCALE %-32s %-6s median %8s slowest %8s\n", c.name, reader.Role, timing.median.Round(10*time.Microsecond), timing.slowest.Round(10*time.Microsecond)); err != nil {
					t.Fatal(err)
				}
				if timing.median > budget && !c.unbudgeted {
					t.Errorf("%s for the %s took %s, over the %s budget; scans: %s", c.name, reader.Role, timing.median, budget, scanLines(plan))
				}
			}
			if os.Getenv("WITMOOT_SCALE_PLANS") != "" {
				if _, err := fmt.Fprintf(out, "PLAN %s\n  %s\n", c.name, strings.Join(plan, "\n  ")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func first(query string, _ []any) string { return query }
func second(_ string, args []any) []any  { return args }

// scanLines keeps the plan steps that walk a table or index.
func scanLines(plan []string) string {
	var scans []string
	for _, line := range plan {
		if strings.HasPrefix(line, "SCAN ") && !strings.HasPrefix(line, "SCAN CONSTANT") && line != "SCAN r" {
			scans = append(scans, line)
		}
	}
	return strings.Join(scans, "; ")
}
