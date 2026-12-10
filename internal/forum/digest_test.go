// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airencracken/comfylib/smtp"
)

// digestMailer records digests and can fail on demand. It is safe for
// concurrent use.
type digestMailer struct {
	mu      sync.Mutex
	sent    []smtp.Message
	failing bool
}

func (m *digestMailer) Enabled() bool { return true }

func (m *digestMailer) Send(_ context.Context, msg smtp.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing {
		return errors.New("relay down")
	}
	m.sent = append(m.sent, msg)
	return nil
}

func (m *digestMailer) messages() []smtp.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]smtp.Message(nil), m.sent...)
}

// fakeClock is a settable time source.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

type digestFixture struct {
	accessFixture
	mailer *digestMailer
	clock  *fakeClock
	// slot is the reader's next digest time.
	slot time.Time
}

// digestSetup gives the reader an email address and a digest due an hour
// from now in Berlin time, with the clock at now.
func digestSetup(t *testing.T) digestFixture {
	t.Helper()
	f := digestFixture{accessFixture: privateBoardFixture(t), mailer: &digestMailer{}, clock: &fakeClock{now: time.Now()}}
	f.app.mailer, f.app.now, f.app.config.BaseURL = f.mailer, f.clock.Now, "https://forum.example"
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	next := f.clock.Now().Add(time.Hour).In(berlin)
	day := int(next.Weekday())
	if day == 0 {
		day = 7
	}
	f.slot = time.Date(next.Year(), next.Month(), next.Day(), next.Hour(), 0, 0, 0, berlin)
	if _, err := f.app.store.db.Exec("UPDATE users SET email='reader@example.org', timezone='Europe/Berlin' WHERE id=?1; UPDATE users SET confirmed_email=email WHERE id=?1", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.setDigestSchedule(t.Context(), f.reader.ID, digestSchedule{Enabled: true, Day: day, Hour: next.Hour()}, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f digestFixture) send(t *testing.T, at time.Time) []smtp.Message {
	t.Helper()
	f.clock.Set(at)
	before := len(f.mailer.messages())
	if err := f.app.SendDigests(t.Context()); err != nil {
		t.Fatal(err)
	}
	return f.mailer.messages()[before:]
}

func TestDigestSlotsFollowTheMembersWeek(t *testing.T) {
	t.Parallel()
	berlin, _ := time.LoadLocation("Europe/Berlin")
	auckland, _ := time.LoadLocation("Pacific/Auckland")
	for _, c := range []struct {
		now       time.Time
		location  *time.Location
		day, hour int
		slot      string
		week      string
	}{
		// A Wednesday; Monday 08:00 was earlier the same week.
		{time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), time.UTC, 1, 8, "2026-12-07 08:00 UTC", "2026-W50"},
		// Sunday is the last day of an ISO week.
		{time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC), time.UTC, 7, 22, "2026-12-13 22:00 UTC", "2026-W50"},
		// Late Sunday in UTC is already Monday in Auckland: a new week there.
		{time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC), auckland, 1, 9, "2026-12-14 09:00 NZDT", "2026-W51"},
		// Week 53 at the year's end, then week 1 of the next ISO year.
		{time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC), time.UTC, 4, 9, "2026-12-31 09:00 UTC", "2026-W53"},
		{time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC), time.UTC, 1, 9, "2027-01-04 09:00 UTC", "2027-W01"},
		// The spring change skips 02:00 in Berlin; the slot moves to 03:00.
		{time.Date(2027, 3, 28, 12, 0, 0, 0, time.UTC), berlin, 7, 2, "2027-03-28 03:00 CEST", "2027-W12"},
	} {
		slot, week := digestSlot(c.now, c.location, c.day, c.hour)
		if got := slot.Format("2006-01-02 15:04 MST"); got != c.slot || week != c.week {
			t.Errorf("digestSlot(%s, %s, %d, %d) = %s %s, want %s %s", c.now, c.location, c.day, c.hour, got, week, c.slot, c.week)
		}
	}
}

func TestDigestIsSentOnceAtTheChosenTime(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "A reply @reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, 1, f.writer.ID, "Garden club", "Who is in?", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	if sent := f.send(t, f.slot.Add(-time.Minute)); len(sent) != 0 {
		t.Fatal("a digest went out before its time")
	}
	sent := f.send(t, f.slot.Add(time.Minute))
	if len(sent) != 1 {
		t.Fatalf("%d digests at the chosen time", len(sent))
	}
	message := sent[0]
	if message.To != "reader@example.org" || message.Subject != "Your week on Our little board" {
		t.Fatalf("digest headers: %+v", message)
	}
	for _, want := range []string{
		"Hello reader,",
		"Mentions (1)\n", "- writer mentioned you in \"Secret party plans\" (Hidden planning room)",
		"New conversations (2)\n", "- \"Garden club\" in The kitchen table, started by writer\n  https://forum.example/topics/",
		"Conversations with new replies (1)\n", "- \"Secret party plans\" in Hidden planning room: 1 new reply\n  https://forum.example/topics/",
		"https://forum.example/account#account-digest",
		"https://forum.example/digest/unsubscribe?member=",
	} {
		if !strings.Contains(message.Body, want) {
			t.Errorf("the digest lacks %q:\n%s", want, message.Body)
		}
	}
	// Every link points at the forum, and there is nothing to load remotely.
	for _, link := range regexp.MustCompile(`https?://\S+`).FindAllString(message.Body, -1) {
		if !strings.HasPrefix(link, "https://forum.example/") {
			t.Errorf("a link leaves the forum: %s", link)
		}
	}
	if strings.Contains(message.Body, "<img") || strings.Contains(message.Body, "<html") {
		t.Fatal("the digest carries HTML")
	}
	// Later the same week nothing more is sent, even with news since.
	late, err := s.CreateTopic(ctx, 1, f.writer.ID, "Late news", "Just in", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE topics SET created_at=? WHERE id=?", f.slot.Add(90*time.Second).Unix(), late); err != nil {
		t.Fatal(err)
	}
	if sent := f.send(t, f.slot.Add(2*time.Minute)); len(sent) != 0 {
		t.Fatal("a second digest went out the same week")
	}
	if _, err := s.db.Exec("DELETE FROM posts WHERE topic_id=?1; DELETE FROM topics WHERE id=?1", late); err != nil {
		t.Fatal(err)
	}
	// The next week covers only what came after the last digest.
	if _, err := s.db.Exec("UPDATE topics SET created_at=?1 WHERE title='Garden club'; UPDATE posts SET created_at=?1 WHERE topic_id=(SELECT id FROM topics WHERE title='Garden club')", f.slot.Add(3*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	sent = f.send(t, f.slot.AddDate(0, 0, 7).Add(time.Minute))
	if len(sent) != 1 || strings.Contains(sent[0].Body, "Mentions") || strings.Contains(sent[0].Body, "replies (") || !strings.Contains(sent[0].Body, "New conversations (1)") {
		t.Fatalf("next week's digest: %d %v", len(sent), sent)
	}
}

// A digest starts where the last one ended, so nothing is told twice even
// when two digests are less than a week apart.
func TestDigestStartsWhereTheLastEnded(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	at := f.slot.Add(time.Minute)
	if _, err := s.db.Exec("UPDATE posts SET created_at=?1; UPDATE topics SET created_at=?1", at.AddDate(0, -1, 0).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO digest_sends(user_id,week,claimed_at,items) VALUES(?,'2000-W01',?,3)", f.reader.ID, at.Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	for title, age := range map[string]time.Duration{"Already told": 72 * time.Hour, "Not yet told": 24 * time.Hour} {
		id, err := s.CreateTopic(ctx, 1, f.writer.ID, title, "Hello", AudiencePublic)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE topics SET created_at=? WHERE id=?", at.Add(-age).Unix(), id); err != nil {
			t.Fatal(err)
		}
	}
	sent := f.send(t, at)
	if len(sent) != 1 || !strings.Contains(sent[0].Body, "Not yet told") || strings.Contains(sent[0].Body, "Already told") {
		t.Fatalf("digest after a recent one: %v", sent)
	}
}

func TestDigestShowsOnlyWhatTheMemberMayReadAtSendTime(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Hidden news @reader"); err != nil {
		t.Fatal(err)
	}
	// Archived boards, removed posts and the member's own posts stay out.
	archived, err := s.SaveBoard(ctx, f.owner.ID, Board{Name: "Old room", Category: "Past"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, archived, f.writer.ID, "Archived chat", "Long ago", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE boards SET archived=1 WHERE id=?", archived); err != nil {
		t.Fatal(err)
	}
	removed, err := s.CreateTopic(ctx, 1, f.writer.ID, "Removed chat", "Gone", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE posts SET removed=1, body=? WHERE topic_id=?", removedMessage, removed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, 1, f.reader.ID, "My own chat", "Mine", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	owners, err := s.CreateTopic(ctx, 1, f.writer.ID, "Owners only", "Shh", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE topics SET audience='owners' WHERE id=?", owners); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, 1, f.writer.ID, "Open chat", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	// The reader loses the private board after the posts but before sending.
	if _, err := s.db.Exec("DELETE FROM board_members WHERE board_id=? AND user_id=?", f.boardID, f.reader.ID); err != nil {
		t.Fatal(err)
	}
	sent := f.send(t, f.slot.Add(time.Minute))
	if len(sent) != 1 {
		t.Fatalf("%d digests", len(sent))
	}
	body := sent[0].Body
	for _, hidden := range []string{"Secret party plans", "Hidden planning room", "Hidden news", "Archived chat", "Removed chat", "My own chat", "Owners only", "Mentions"} {
		if strings.Contains(body, hidden) {
			t.Errorf("the digest shows %q:\n%s", hidden, body)
		}
	}
	if !strings.Contains(body, "Open chat") {
		t.Fatalf("the digest lost what the reader can see:\n%s", body)
	}
}

func TestDigestListsPollsClosingSoon(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	topic, err := s.CreateTopic(ctx, 1, f.writer.ID, "Picnic day", "Pick one", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	var post int64
	if err := s.db.QueryRow("SELECT id FROM posts WHERE topic_id=?", topic).Scan(&post); err != nil {
		t.Fatal(err)
	}
	closes := f.slot.Add(48 * time.Hour).Unix()
	if _, err := s.db.Exec("INSERT INTO topic_polls(topic_id,post_id,question,closes_at) VALUES(?,?,'Which Saturday?',?)", topic, post, closes); err != nil {
		t.Fatal(err)
	}
	later, err := s.CreateTopic(ctx, 1, f.writer.ID, "Far off", "Later", AudiencePublic)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT id FROM posts WHERE topic_id=?", later).Scan(&post); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO topic_polls(topic_id,post_id,question,closes_at) VALUES(?,?,'Next year?',?)", later, post, f.slot.Add(30*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	sent := f.send(t, f.slot.Add(time.Minute))
	if len(sent) != 1 {
		t.Fatalf("%d digests", len(sent))
	}
	berlin, _ := time.LoadLocation("Europe/Berlin")
	stamp := (Page{timezone: berlin}).Stamp(closes)
	if !strings.Contains(sent[0].Body, "Polls closing soon (1)") || !strings.Contains(sent[0].Body, "Which Saturday? (\"Picnic day\" in The kitchen table) closes "+stamp+"; you have not voted") {
		t.Fatalf("polls section:\n%s", sent[0].Body)
	}
	if strings.Contains(sent[0].Body, "Next year?") {
		t.Fatal("a poll closing next month was listed")
	}
}

func TestDigestSkipsQuietWeeksAndUnreachableMembers(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s := f.app.store
	if _, err := s.db.Exec("UPDATE posts SET created_at=?1; UPDATE topics SET created_at=?1", f.slot.AddDate(0, -1, 0).Unix()); err != nil {
		t.Fatal(err)
	}
	// Nothing new: no email, but the week is done.
	if sent := f.send(t, f.slot.Add(time.Minute)); len(sent) != 0 {
		t.Fatal("a quiet week sent a digest")
	}
	var items int
	if err := s.db.QueryRow("SELECT items FROM digest_sends WHERE user_id=?", f.reader.ID).Scan(&items); err != nil || items != 0 {
		t.Fatalf("the quiet week was not recorded: %d %v", items, err)
	}
	next := f.slot.AddDate(0, 0, 7)
	if _, err := s.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE posts SET created_at=? WHERE id=(SELECT max(id) FROM posts)", next.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE topics SET created_at=? WHERE id=(SELECT max(id) FROM topics)", next.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, setup, undo string
	}{
		{"no email", "UPDATE users SET email='' WHERE id=?", "UPDATE users SET email='reader@example.org' WHERE id=?1; UPDATE users SET confirmed_email=email WHERE id=?1"},
		{"suspended", "UPDATE users SET suspended=1 WHERE id=?", "UPDATE users SET suspended=0 WHERE id=?"},
		{"turned off", "UPDATE users SET digest_enabled=0 WHERE id=?", "UPDATE users SET digest_enabled=1 WHERE id=?"},
	} {
		if _, err := s.db.Exec(c.setup, f.reader.ID); err != nil {
			t.Fatal(err)
		}
		if sent := f.send(t, next.Add(time.Minute)); len(sent) != 0 {
			t.Errorf("%s: a digest was sent", c.name)
		}
		if recipients, err := s.digestRecipients(t.Context()); err != nil || len(recipients) != 0 {
			t.Errorf("%s: still a recipient: %+v %v", c.name, recipients, err)
		}
		if _, err := s.db.Exec(c.undo, f.reader.ID); err != nil {
			t.Fatal(err)
		}
	}
	// A personal forum shows members nothing, so they get nothing.
	if err := s.SetMode(t.Context(), ModePersonal); err != nil {
		t.Fatal(err)
	}
	if sent := f.send(t, next.Add(2*time.Minute)); len(sent) != 0 {
		t.Fatal("a member got a digest from a personal forum")
	}
}

func TestDigestRetriesAfterAFailedSend(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	f.mailer.failing = true
	f.clock.Set(f.slot.Add(time.Minute))
	if err := f.app.SendDigests(t.Context()); err == nil {
		t.Fatal("a failed send was not reported")
	}
	f.mailer.failing = false
	if sent := f.send(t, f.slot.Add(6*time.Minute)); len(sent) != 1 {
		t.Fatalf("the retry sent %d digests", len(sent))
	}
	if sent := f.send(t, f.slot.Add(11*time.Minute)); len(sent) != 0 {
		t.Fatal("a retried week was sent twice")
	}
}

// Overlapping runs, as from a restart mid-run, still send one per week.
func TestDigestRunsDoNotOverlap(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(f.slot.Add(time.Minute))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- f.app.SendDigests(t.Context()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.mailer.messages()); n != 1 {
		t.Fatalf("%d digests from overlapping runs", n)
	}
}

// Whatever times the scheduler wakes at, each member gets at most one digest
// per week, never before their slot, and never for a slot before they chose.
func TestDigestScheduleProperty(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(3, 5))
	start := f.clock.Now()
	weeks := map[string]int{}
	at := start
	for range 400 {
		at = at.Add(time.Duration(rng.IntN(6*60)) * time.Minute)
		// Keep each week worth a digest.
		if _, err := f.app.store.db.Exec("UPDATE topics SET created_at=? WHERE title='News'", at.Add(-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
		for range f.send(t, at) {
			slot, week := digestSlot(at, f.slot.Location(), int(isoWeekday(f.slot)), f.slot.Hour())
			if at.Before(slot) || slot.Before(start) {
				t.Fatalf("a digest went at %s for slot %s", at, slot)
			}
			weeks[week]++
			if weeks[week] > 1 {
				t.Fatalf("week %s had %d digests", week, weeks[week])
			}
		}
	}
	if len(weeks) < 3 {
		t.Fatalf("only %d weeks had digests over %s", len(weeks), at.Sub(start))
	}
}

func isoWeekday(t time.Time) int {
	if t.Weekday() == time.Sunday {
		return 7
	}
	return int(t.Weekday())
}

func digestUnsubscribeLink(t *testing.T, body string) *url.URL {
	t.Helper()
	match := regexp.MustCompile(`https://forum\.example(/digest/unsubscribe\?\S+)`).FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("no unsubscribe link in:\n%s", body)
	}
	link, err := url.Parse(match[1])
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func TestDigestUnsubscribeTakesOneSignedClick(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	sent := f.send(t, f.slot.Add(time.Minute))
	if len(sent) != 1 {
		t.Fatal("no digest to unsubscribe from")
	}
	link := digestUnsubscribeLink(t, sent[0].Body)
	guest := sessionClient(t, f.app, nil)
	page := guest.request("GET", link.String(), nil, nil)
	requireStatus(t, page, http.StatusOK)
	if !strings.Contains(page.Body.String(), "Stop weekly digests") {
		t.Fatalf("unsubscribe page:\n%s", page.Body.String())
	}
	// Opening the link alone, as a mail scanner would, changes nothing.
	if d, _ := f.app.store.digestSchedule(t.Context(), f.reader.ID); !d.Enabled {
		t.Fatal("opening the link turned digests off")
	}
	query := link.Query()
	for _, forged := range []url.Values{
		{"member": {fmt.Sprint(f.writer.ID)}, "token": query["token"]},
		{"member": query["member"], "token": {strings.Repeat("0", 64)}},
		{"member": query["member"], "token": {query.Get("token")[:63]}},
		{"member": query["member"]},
		{"member": {"-1"}, "token": query["token"]},
		{"member": {query.Get("member"), query.Get("member")}, "token": query["token"]},
	} {
		requireStatus(t, guest.request("GET", "/digest/unsubscribe?"+forged.Encode(), nil, nil), http.StatusNotFound)
		requireStatus(t, guest.post("/digest/unsubscribe", forged), http.StatusNotFound)
	}
	done := guest.post("/digest/unsubscribe", url.Values{"member": query["member"], "token": query["token"]})
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), "Weekly digests stopped") {
		t.Fatalf("unsubscribe: %d\n%s", done.Code, done.Body.String())
	}
	if d, _ := f.app.store.digestSchedule(t.Context(), f.reader.ID); d.Enabled {
		t.Fatal("digests are still on")
	}
	if sent := f.send(t, f.slot.AddDate(0, 0, 7).Add(time.Minute)); len(sent) != 0 {
		t.Fatal("a digest was sent after unsubscribing")
	}
	// The form needs its page's token like every other form.
	requireStatus(t, sessionClient(t, f.app, nil).request("POST", "/digest/unsubscribe", url.Values{"member": query["member"], "token": query["token"]}, nil), http.StatusForbidden)
}

func TestDigestSettings(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	reader := sessionClient(t, f.app, f.reader)
	page := reader.request("GET", "/account", nil, nil).Body.String()
	if !strings.Contains(page, `id="account-digest"`) || !strings.Contains(page, `name="digest" value="on" checked`) || !strings.Contains(page, "Europe/Berlin") || !strings.Contains(page, "It goes to reader@example.org.") {
		t.Fatalf("account digest section:\n%s", page)
	}
	w := reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {"3"}, "hour": {"18"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account?saved=digest#account-digest" {
		t.Fatalf("save digest: %d %s", w.Code, w.Header().Get("Location"))
	}
	if d, err := f.app.store.digestSchedule(t.Context(), f.reader.ID); err != nil || d != (digestSchedule{Enabled: true, Day: 3, Hour: 18}) {
		t.Fatalf("saved schedule: %+v %v", d, err)
	}
	if !strings.Contains(reader.request("GET", "/account?saved=digest", nil, nil).Body.String(), "Your weekly digest setting has been saved.") {
		t.Fatal("no saved notice")
	}
	for _, bad := range []url.Values{
		{"digest": {"on"}, "day": {"0"}, "hour": {"8"}},
		{"digest": {"on"}, "day": {"8"}, "hour": {"8"}},
		{"digest": {"on"}, "day": {"1"}, "hour": {"24"}},
		{"digest": {"on"}, "day": {"1"}, "hour": {"-1"}},
		{"digest": {"on"}, "day": {"Monday"}, "hour": {"8"}},
		{"digest": {"yes"}, "day": {"1"}, "hour": {"8"}},
		{"digest": {"on"}, "day": {"1"}},
		{"digest": {"on", "off"}, "day": {"1"}, "hour": {"8"}},
	} {
		if w := reader.post("/account/digest", bad); w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusBadRequest {
			t.Errorf("digest form %v: %d", bad, w.Code)
		}
	}
	if d, _ := f.app.store.digestSchedule(t.Context(), f.reader.ID); d != (digestSchedule{Enabled: true, Day: 3, Hour: 18}) {
		t.Fatalf("a bad form changed the schedule: %+v", d)
	}
	// Changing the time to one already past this week waits for next week.
	f.clock.Set(f.slot.Add(time.Minute))
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	earlier := f.slot.Add(-2 * time.Hour)
	requireStatus(t, reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {fmt.Sprint(isoWeekday(earlier))}, "hour": {fmt.Sprint(earlier.Hour())}}), http.StatusSeeOther)
	if sent := f.send(t, f.slot.Add(2*time.Minute)); len(sent) != 0 {
		t.Fatal("moving the slot earlier sent a digest at once")
	}
	requireStatus(t, reader.post("/account/digest", url.Values{"digest": {"off"}, "day": {"1"}, "hour": {"8"}}), http.StatusSeeOther)
	if d, _ := f.app.store.digestSchedule(t.Context(), f.reader.ID); d.Enabled {
		t.Fatal("turning the digest off did not stick")
	}
}

func TestDigestIsVisiblyUnavailableWithoutMail(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		mailer smtp.Sender
		base   string
	}{
		{"no relay", smtp.Disabled{}, "https://forum.example"},
		{"no public address", &digestMailer{}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := digestSetup(t)
			if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
				t.Fatal(err)
			}
			f.app.mailer, f.app.config.BaseURL = c.mailer, c.base
			reader := sessionClient(t, f.app, f.reader)
			page := reader.request("GET", "/account", nil, nil).Body.String()
			if !strings.Contains(page, "Weekly digests are not available here") || strings.Contains(page, `action="/account/digest"`) {
				t.Fatalf("account page:\n%s", page)
			}
			requireStatus(t, reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {"1"}, "hour": {"8"}}), http.StatusConflict)
			f.clock.Set(f.slot.Add(time.Minute))
			if err := f.app.SendDigests(t.Context()); err != nil {
				t.Fatal(err)
			}
			var claims int
			if err := f.app.store.db.QueryRow("SELECT count(*) FROM digest_sends").Scan(&claims); err != nil || claims != 0 {
				t.Fatalf("%d weeks claimed without mail: %v", claims, err)
			}
		})
	}
}

func TestDigestRoutesExist(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	reader := sessionClient(t, f.app, f.reader)
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/", nil, nil)
	if w := guest.post("/account/digest", url.Values{"digest": {"on"}, "day": {"1"}, "hour": {"8"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("guest digest setting: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := reader.request("GET", "/account/digest", nil, nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /account/digest: %d", w.Code)
	}
	requireStatus(t, guest.request("GET", "/digest/unsubscribe", nil, nil), http.StatusNotFound)
	if w := guest.request("PUT", "/digest/unsubscribe", nil, nil); w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusForbidden {
		t.Errorf("PUT /digest/unsubscribe: %d", w.Code)
	}
}

func TestDigestSchema(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s := f.app.store
	for _, c := range []struct {
		name string
		sql  string
		args []any
	}{
		{"day 0", "UPDATE users SET digest_day=0 WHERE id=?", []any{f.reader.ID}},
		{"day 8", "UPDATE users SET digest_day=8 WHERE id=?", []any{f.reader.ID}},
		{"hour 24", "UPDATE users SET digest_hour=24 WHERE id=?", []any{f.reader.ID}},
		{"enabled 2", "UPDATE users SET digest_enabled=2 WHERE id=?", []any{f.reader.ID}},
		{"week text", "INSERT INTO digest_sends(user_id,week,claimed_at) VALUES(?,'last week',1)", []any{f.reader.ID}},
		{"week 60", "INSERT INTO digest_sends(user_id,week,claimed_at) VALUES(?,'2026-W60',1)", []any{f.reader.ID}},
		{"no claim time", "INSERT INTO digest_sends(user_id,week,claimed_at) VALUES(?,'2026-W50',0)", []any{f.reader.ID}},
		{"negative items", "INSERT INTO digest_sends(user_id,week,claimed_at,items) VALUES(?,'2026-W50',1,-1)", []any{f.reader.ID}},
		{"unknown member", "INSERT INTO digest_sends(user_id,week,claimed_at) VALUES(99999,'2026-W50',1)", nil},
		{"short key", "UPDATE settings SET digest_key='abc'", nil},
	} {
		if _, err := s.db.Exec(c.sql, c.args...); err == nil {
			t.Errorf("%s was accepted", c.name)
		}
	}
	key, err := s.digestKey(t.Context())
	if err != nil || len(key) != 32 {
		t.Fatalf("the migration did not make a signing key: %v", err)
	}
	if !validUnsubscribe(key, 7, unsubscribeToken(key, 7)) || validUnsubscribe(key, 8, unsubscribeToken(key, 7)) || validUnsubscribe(key, 0, unsubscribeToken(key, 0)) {
		t.Fatal("unsubscribe tokens do not bind to their member")
	}
}
