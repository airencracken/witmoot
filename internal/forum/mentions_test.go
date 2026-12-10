// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseMentionsIsConservative(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 25)
	for _, c := range []struct {
		body string
		want []string
	}{
		{"@alex hello", []string{"alex"}},
		{"Hello @Alex, and @alex again", []string{"alex"}},
		{"(@jules) [@sam] {@rory} \"@ivy\" '@kit'", []string{"jules", "sam", "rory", "ivy", "kit"}},
		{"Ask @alex.", []string{"alex"}},
		{"@alex: are you in?", []string{"alex"}},
		{"@alex!? @bea; @cal_2 @dee-e", []string{"alex", "bea", "cal_2", "dee-e"}},
		{"write to alex@example.com", nil},
		{"<alex@example.com>", nil},
		{"mail me at me@alex", nil},
		{"@alex@example.com", nil},
		{"@alex.example.com is a host", nil},
		{"see @alex/notes", nil},
		{"https://example.com/@alex and http://x.example/users/@sam", nil},
		{"before https://example.com/@alex after @sam", []string{"sam"}},
		{"`@alex` and ``code `@sam` here`` and @ivy", []string{"ivy"}},
		{"```\n@alex in a fence\n```\n@sam outside", []string{"sam"}},
		{"an unclosed ` tick, then @alex", []string{"alex"}},
		{"a stray `@alex is not a mention", nil},
		{"@al is too short, @" + long + " too long", nil},
		{"@@alex", nil},
		{"x@alex", nil},
		{"#@alex", nil},
		{"@alex#tag @bea+1 @cal=2 @dee%", nil},
		{" @alex non-breaking space", []string{"alex"}},
		{"é@alex", nil},
		{"", nil},
	} {
		if got := parseMentions(c.body); !slices.Equal(got, c.want) {
			t.Errorf("parseMentions(%q)=%q, want %q", c.body, got, c.want)
		}
	}
	var names []string
	for i := range 15 {
		names = append(names, fmt.Sprintf("@member%02d", i))
	}
	if got := parseMentions(strings.Join(names, " ")); len(got) != maxMentions || got[maxMentions-1] != "member09" {
		t.Fatalf("the mention cap kept %q", got)
	}
}

// Property: whatever the text, the names are valid, lowercase, distinct and
// capped, and parsing never panics or takes long on hostile input.
func TestParseMentionsProperty(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(5, 8))
	alphabet := []rune("ab_-@`.:/ \n(\"'xyzAB09é\u202e\x00@@``")
	for range 3000 {
		runes := make([]rune, random.IntN(120))
		for i := range runes {
			runes[i] = alphabet[random.IntN(len(alphabet))]
		}
		checkMentions(t, string(runes))
	}
	started := time.Now()
	hostile := strings.Repeat("`@aaa ", 4000) + strings.Repeat("@", 20000)
	checkMentions(t, hostile)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("parsing a hostile post took %s", elapsed)
	}
}

func checkMentions(t *testing.T, body string) {
	t.Helper()
	names := parseMentions(body)
	if len(names) > maxMentions {
		t.Fatalf("%d names from %q", len(names), body)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if !usernamePattern.MatchString(name) || name != strings.ToLower(name) || seen[name] {
			t.Fatalf("bad name %q from %q", name, body)
		}
		seen[name] = true
	}
}

func FuzzParseMentions(f *testing.F) {
	for _, seed := range []string{"@alex", "a@b.c", "`@x`", "https://x/@y @z", "```@a```@bbb"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) { checkMentions(t, body) })
}

func mentionCount(t *testing.T, f accessFixture, user *User) int {
	t.Helper()
	n, err := f.app.store.unreadMentions(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMentionsNotifyOnlyMembersWhoCanRead(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	sam := &User{ID: testMember(t, s, "sam"), Role: "member"}
	if _, err := s.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'read')", f.boardID, sam.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE users SET suspended=1 WHERE id=?", sam.ID); err != nil {
		t.Fatal(err)
	}
	writer := sessionClient(t, f.app, f.writer)
	reply := func(body string) *http.Response {
		w := writer.post(fmt.Sprintf("/topics/%d/replies", f.topicID), url.Values{"body": {body}})
		return w.Result()
	}
	// The author sees the same answer whether or not a name can read.
	readable := reply("Over to you @reader")
	hidden := reply("And @outsider, @SAM and @nobody-here and @writer")
	if readable.StatusCode != http.StatusSeeOther || hidden.StatusCode != http.StatusSeeOther {
		t.Fatalf("replies: %d %d", readable.StatusCode, hidden.StatusCode)
	}
	if n := mentionCount(t, f, f.reader); n != 1 {
		t.Fatalf("reader has %d mentions, want 1", n)
	}
	var stored int
	if err := s.db.QueryRow("SELECT count(*) FROM mentions").Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("%d mentions stored for people who cannot read or wrote it: %v", stored, err)
	}
	for _, user := range []*User{f.outsider, f.writer} {
		w := sessionClient(t, f.app, user).request("GET", "/recent/mentions", nil, nil)
		requireStatus(t, w, http.StatusOK)
		if strings.Contains(w.Body.String(), "Secret party plans") {
			t.Fatal("a member who cannot read was shown the conversation")
		}
	}
	inbox := sessionClient(t, f.app, f.reader)
	w := inbox.request("GET", "/recent/mentions", nil, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "Secret party plans") || !strings.Contains(body, "1 new") ||
		!strings.Contains(body, "Mark all as read") || !strings.Contains(body, `class="topic-row mention-row unread"`) {
		t.Fatalf("reader's inbox: %d %s", w.Code, body)
	}
	if w := inbox.request("GET", "/recent/unread", nil, nil); !strings.Contains(w.Body.String(), `href="/recent/mentions"`) || !strings.Contains(w.Body.String(), "1 new") {
		t.Fatal("Unread replies does not link to Mentions with its count")
	}
	// Reading the conversation reads the mention.
	requireStatus(t, inbox.request("GET", fmt.Sprintf("/topics/%d?page=1", f.topicID), nil, nil), http.StatusOK)
	if n := mentionCount(t, f, f.reader); n != 0 {
		t.Fatalf("reading the post left %d mentions unread", n)
	}
	if w := inbox.request("GET", "/recent/mentions", nil, nil); !strings.Contains(w.Body.String(), "Secret party plans") || strings.Contains(w.Body.String(), "Mark all as read") {
		t.Fatal("a read mention left the inbox or still offered to mark it read")
	}
	// Losing access hides the mention without deleting it.
	if _, err := s.db.Exec("DELETE FROM board_members WHERE board_id=? AND user_id=?", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if w := inbox.request("GET", "/recent/mentions", nil, nil); strings.Contains(w.Body.String(), "Secret party plans") {
		t.Fatal("a mention outlived the member's access")
	}
}

func TestEditedMentionsNotifyOnlyNewNames(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	extra := &User{ID: testMember(t, s, "ivy"), Role: "member"}
	if _, err := s.db.Exec("INSERT INTO board_members(board_id,user_id,access) VALUES(?,?,'read')", f.boardID, extra.ID); err != nil {
		t.Fatal(err)
	}
	id, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Hello @reader")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.markMentionsRead(ctx, f.reader, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EditPost(ctx, id, f.writer.ID, "Hello @reader and @ivy", 0); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, f.reader) != 0 || mentionCount(t, f, extra) != 1 {
		t.Fatalf("after adding ivy: reader %d, ivy %d", mentionCount(t, f, f.reader), mentionCount(t, f, extra))
	}
	// Taking a name out withdraws an unread mention; putting it back does not
	// notify twice.
	if _, err := s.EditPost(ctx, id, f.writer.ID, "Hello @reader", 1); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, extra) != 0 {
		t.Fatal("a name taken out of a post left its mention")
	}
	if _, err := s.EditPost(ctx, id, f.writer.ID, "Hello again @reader", 2); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, f.reader) != 0 {
		t.Fatal("an edit that kept a name notified it again")
	}
	// A read mention whose name is taken out and put back stays read.
	if _, err := s.EditPost(ctx, id, f.writer.ID, "Hello again", 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EditPost(ctx, id, f.writer.ID, "Hello again @reader", 4); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, f.reader) != 0 {
		t.Fatal("putting a name back notified it a second time")
	}
	// Through the edit route as well.
	writer := sessionClient(t, f.app, f.writer)
	writer.request("GET", fmt.Sprintf("/posts/%d/edit", id), nil, nil)
	requireStatus(t, writer.post(fmt.Sprintf("/posts/%d/edit", id), url.Values{"body": {"Hello again @reader and @IVY"}, "revision": {"5"}}), http.StatusSeeOther)
	if mentionCount(t, f, extra) != 1 {
		t.Fatal("the edit route did not notify a newly added name")
	}
	// A removed post takes its mentions with it.
	if _, err := s.RemovePost(ctx, f.owner.ID, id, 6, false); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := s.db.QueryRow("SELECT count(*) FROM mentions WHERE post_id=?", id).Scan(&kept); err != nil || kept != 0 || mentionCount(t, f, extra) != 0 {
		t.Fatalf("a removed post kept %d mentions: %v", kept, err)
	}
}

func TestMembersCanTurnMentionsOff(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	reader := sessionClient(t, f.app, f.reader)
	reader.request("GET", "/account", nil, nil)
	for _, bad := range []url.Values{{}, {"mentions": {"maybe"}}, {"mentions": {"on", "off"}}} {
		requireStatus(t, reader.post("/account/mentions", bad), http.StatusBadRequest)
	}
	w := reader.post("/account/mentions", url.Values{"mentions": {"off"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account?saved=mentions#account-notifications" {
		t.Fatalf("saving the setting: %d %s", w.Code, w.Header().Get("Location"))
	}
	if page := reader.request("GET", "/account?saved=mentions", nil, nil).Body.String(); !strings.Contains(page, `value="off" checked`) || !strings.Contains(page, "Your mention setting has been saved.") {
		t.Fatal("the account page does not show mentions as off")
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Are you there @reader?"); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, f.reader) != 0 {
		t.Fatal("a member with mentions off was notified")
	}
	if page := reader.request("GET", "/recent/mentions", nil, nil).Body.String(); !strings.Contains(page, "Mentions are turned off") {
		t.Fatal("the inbox does not say mentions are off")
	}
	requireStatus(t, reader.post("/account/mentions", url.Values{"mentions": {"on"}}), http.StatusSeeOther)
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Now @reader?"); err != nil {
		t.Fatal(err)
	}
	if mentionCount(t, f, f.reader) != 1 {
		t.Fatal("turning mentions back on did not collect new ones")
	}
	// Without the form token nothing changes.
	w = reader.request("POST", "/account/mentions", url.Values{"mentions": {"off"}}, nil)
	if w.Code == http.StatusSeeOther {
		t.Fatal("the setting changed without a CSRF token")
	}
	if enabled, err := s.mentionsEnabled(ctx, f.reader.ID); err != nil || !enabled {
		t.Fatal("a forged request turned mentions off")
	}
}

func TestMarkAllMentionsRead(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	for range 3 {
		if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Ping @reader"); err != nil {
			t.Fatal(err)
		}
	}
	reader := sessionClient(t, f.app, f.reader)
	reader.request("GET", "/recent/mentions", nil, nil)
	if w := reader.request("POST", "/recent/mentions/read", url.Values{}, nil); w.Code == http.StatusSeeOther || mentionCount(t, f, f.reader) != 3 {
		t.Fatal("marking read worked without a CSRF token")
	}
	w := reader.post("/recent/mentions/read", nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/recent/mentions?saved=read" || mentionCount(t, f, f.reader) != 0 {
		t.Fatalf("mark all read: %d %s, %d left", w.Code, w.Header().Get("Location"), mentionCount(t, f, f.reader))
	}
	if !strings.Contains(reader.request("GET", "/recent/mentions?saved=read", nil, nil).Body.String(), "All mentions are marked as read.") {
		t.Fatal("no confirmation after marking all read")
	}
	if n := mentionCount(t, f, f.writer); n != 0 {
		t.Fatalf("another member's mentions changed: %d", n)
	}
}

func TestMentionRoutesExist(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := sessionClient(t, f.app, f.reader)
	guest := sessionClient(t, f.app, nil)
	requireStatus(t, reader.request("GET", "/recent/mentions", nil, nil), http.StatusOK)
	requireStatus(t, guest.request("GET", "/recent/mentions", nil, nil), http.StatusSeeOther)
	if w := guest.post("/recent/mentions/read", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("a guest marking mentions read: %d %s", w.Code, w.Header().Get("Location"))
	}
	for _, route := range []struct{ method, path string }{
		{"POST", "/recent/mentions"}, {"GET", "/recent/mentions/read"}, {"GET", "/account/mentions"},
	} {
		w := reader.request(route.method, route.path, url.Values{"csrf": {reader.cookies[f.app.cookieName("csrf")].Value}}, nil)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d, want 405", route.method, route.path, w.Code)
		}
	}
	for _, bad := range []string{"0", "-1", "abc", "100001"} {
		requireStatus(t, reader.request("GET", "/recent/mentions?page="+bad, nil, nil), http.StatusBadRequest)
	}
}

// A post and its mentions are written together: a failure recording a
// mention leaves no post behind.
func TestMentionsAreWrittenWithTheirPost(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_mentions BEFORE INSERT ON mentions BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := s.db.QueryRow("SELECT count(*) FROM posts").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Hi @reader"); err == nil {
		t.Fatal("the reply succeeded although its mention failed")
	}
	if _, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "New one", "Hi @reader", AudienceMembers); err == nil {
		t.Fatal("the conversation started although its mention failed")
	}
	var after int
	if err := s.db.QueryRow("SELECT count(*) FROM posts").Scan(&after); err != nil || after != before {
		t.Fatalf("posts went from %d to %d: %v", before, after, err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "No names here"); err != nil {
		t.Fatalf("a post without mentions failed: %v", err)
	}
}

func TestMentionSchema(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	id, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Hi @reader")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"UPDATE users SET mentions_enabled=2 WHERE id=1",
		fmt.Sprintf("UPDATE mentions SET read_at=0 WHERE post_id=%d", id),
		fmt.Sprintf("INSERT INTO mentions(post_id,user_id,topic_id,created_at) VALUES(%d,%d,%d,1)", id, f.reader.ID, f.topicID),
		fmt.Sprintf("INSERT INTO mentions(post_id,user_id,topic_id,created_at) VALUES(999999,%d,%d,1)", f.reader.ID, f.topicID),
	} {
		if _, err := s.db.Exec(statement); err == nil {
			t.Errorf("schema accepted %s", statement)
		}
	}
	if _, err := s.db.Exec("UPDATE users SET deleted=1, suspended=1, password_hash='', email='', can_invite=0 WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRow("SELECT count(*) FROM mentions WHERE user_id=?", f.reader.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("a deleted account kept %d mentions: %v", left, err)
	}
}

// In Personal mode only owners can read, so members are never notified.
func TestMentionsFollowTheForumMode(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	topic, err := s.CreateTopic(ctx, 1, f.owner.ID, "Open chat", "Hello", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMode(ctx, ModePersonal); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, topic, f.owner.ID, "@reader can you see this?"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM mentions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d mentions in Personal mode: %v", n, err)
	}
}

// Mentions in conversations the member can no longer read are dropped
// before the page is cut, so they cannot push readable ones off it.
func TestHiddenMentionsDoNotCrowdTheInbox(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	open, err := s.CreateTopic(ctx, 1, f.writer.ID, "Open board chat", "Morning @reader", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	for range pageSize + 1 {
		if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Psst @reader"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec("DELETE FROM board_members WHERE board_id=? AND user_id=?", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	mentions, more, err := s.mentions(ctx, f.reader, pageSize, 0)
	if err != nil || more || len(mentions) != 1 || mentions[0].Post.TopicID != open {
		t.Fatalf("inbox after losing access: %d mentions, more=%v, err=%v", len(mentions), more, err)
	}
	if n := mentionCount(t, f, f.reader); n != 1 {
		t.Fatalf("unread count %d, want 1", n)
	}
}
