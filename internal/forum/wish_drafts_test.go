//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// The SSH editor shares drafts with the browser: it opens with the saved
// draft, keeps what was typed when closed, and posting removes it.
func TestWishComposerSharesDrafts(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	if err := s.saveDraft(ctx, *f.writer, draftTarget{topic: f.topicID}, "", "Started in the browser"); err != nil {
		t.Fatal(err)
	}
	m := wishFor(t, f.app, "writer", f.boardID, f.topicID)
	model, _ := m.compose()
	m = model.(wishModel)
	if m.draft.body.Value() != "Started in the browser" || m.draft.notice != "Restored your saved draft." {
		t.Fatalf("the editor did not restore the draft: %q %q", m.draft.body.Value(), m.draft.notice)
	}
	model, _ = m.Update(tea.PasteMsg{Content: ", finished over SSH"})
	m = model.(wishModel)
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = model.(wishModel)
	if m.draft != nil || !strings.Contains(m.notice, "Draft saved") {
		t.Fatalf("closing the editor did not report the saved draft: %q", m.notice)
	}
	d, err := s.loadDraft(ctx, f.writer, draftTarget{topic: f.topicID})
	if err != nil || d.Body != "Started in the browser, finished over SSH" {
		t.Fatalf("saved draft: %q %v", d.Body, err)
	}
	// Posting removes it.
	model, _ = m.compose()
	m = model.(wishModel)
	model, cmd := m.sendDraft()
	m = model.(wishModel)
	if cmd == nil {
		t.Fatal("the restored draft was not sent")
	}
	m = wishSettle(t, m, cmd)
	if d, err := s.loadDraft(ctx, f.writer, draftTarget{topic: f.topicID}); err != nil || d.UpdatedAt != 0 {
		t.Fatalf("posting left the draft: %+v %v", d, err)
	}
	// Emptying the editor and closing it leaves no draft.
	model, _ = m.compose()
	m = model.(wishModel)
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if notice := model.(wishModel).notice; notice != "" {
		t.Fatalf("closing an empty editor said %q", notice)
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM drafts").Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d drafts after closing an empty editor: %v", n, err)
	}
	// A new conversation keeps its title too, per board.
	m = wishFor(t, f.app, "writer", f.boardID, 0)
	m.audience, m.audienceLabel = AudienceMembers, "Selected board members"
	model, _ = m.compose()
	m = model.(wishModel)
	model, _ = m.Update(tea.PasteMsg{Content: "Weekend"})
	m = model.(wishModel)
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = model.(wishModel)
	if d, err := s.loadDraft(ctx, f.writer, draftTarget{board: f.boardID}); err != nil || d.Title != "Weekend" {
		t.Fatalf("board draft: %+v %v", d, err)
	}
	// A reader cannot keep a draft where they cannot write.
	reader := wishFor(t, f.app, "reader", f.boardID, f.topicID)
	if notice := reader.keepDraft("", "Not allowed"); notice != "Your draft could not be saved." {
		t.Fatalf("a reader's draft: %q", notice)
	}
}
