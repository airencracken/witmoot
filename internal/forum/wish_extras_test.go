//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"strings"
	"testing"
	"time"
)

func TestWishThreadShowsPollAndEventResults(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	app := f.app
	id := extrasTopic(t, f, f.writer.ID)
	if err := app.store.votePoll(t.Context(), id, f.writer.ID, []int{2}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.respondToEvent(t.Context(), id, f.writer.ID, "yes", 2); err != nil {
		t.Fatal(err)
	}
	if err := app.store.SetTimezone(t.Context(), f.reader.ID, "Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	active := func(name string) func() (User, error) {
		return func() (User, error) { return app.wishAccount(t.Context(), name) }
	}
	m := wishModel{app: app, ctx: t.Context(), width: 120, height: 80, account: active("reader"), boardID: f.boardID, topicID: id, loading: true}
	result := m.load()().(wishResult)
	if result.err != nil || result.poll == nil || result.event == nil {
		t.Fatalf("reader's terminal view lacks the poll or event: %+v", result)
	}
	updated, _ := m.Update(result)
	view := updated.(wishModel).View().Content
	starts := time.Unix(result.event.StartsAt, 0).In(displayTimezone("Asia/Tokyo")).Format("15:04 JST")
	for _, want := range []string{"Who's coming: ", starts, "3 coming, 0 maybe", "Coming: writer (+2)", "Poll: What shall we eat? (one answer)",
		"Curry <hot>: 1 vote, 100% (writer)", "Pasta: 0 votes, 0%", "Votes are not anonymous.", "Vote in the browser."} {
		if !strings.Contains(view, want) {
			t.Fatalf("terminal view missing %q:\n%s", want, view)
		}
	}
	m.account = active("outsider")
	if result := m.load()().(wishResult); result.err == nil || result.poll != nil || result.event != nil {
		t.Fatal("terminal view delivered a hidden poll or event")
	}
	if text := wishExtras(&topicEvent{StartsAt: 1, Place: "\x1b[31mred"}, &topicPoll{Question: "\x1b]8;;evil\x07Q", Closed: true}, nil); strings.Contains(text, "\x1b") {
		t.Fatal("terminal control sequences reached the view")
	}
}
