//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func wishFor(t *testing.T, app *App, name string, boardID, topicID int64) wishModel {
	t.Helper()
	return wishModel{
		app: app, ctx: t.Context(), width: 95, height: 22, boardID: boardID, topicID: topicID,
		account: func() (User, error) { return app.wishAccount(t.Context(), name) },
	}
}

func TestWishDraftChecksTextAndPreservesEdits(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	m := wishFor(t, f.app, "writer", f.boardID, 0)
	m.audience, m.audienceLabel = AudienceMembers, "Selected board members"
	model, _ := m.compose()
	m = model.(wishModel)
	model, cmd := m.sendDraft()
	m = model.(wishModel)
	if cmd != nil || !strings.Contains(m.draft.notice, "Give your conversation a title") {
		t.Fatal("empty draft reached the store")
	}
	model, _ = m.Update(tea.PasteMsg{Content: "Next\x1b]52;c;secret\a\u202e topic\nName"})
	m = model.(wishModel)
	if got := m.draft.title.Value(); got != "Next topic Name" {
		t.Fatalf("title was not sanitized: %q", got)
	}
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = model.(wishModel)
	model, _ = m.Update(tea.PasteMsg{Content: "First line\r\nSecond line"})
	m = model.(wishModel)
	model, _ = m.Update(tea.PasteMsg{Content: strings.Repeat("z", postBodyLimit)})
	m = model.(wishModel)
	if got := m.draft.body.Value(); got != "First line\nSecond line" || !strings.Contains(m.draft.notice, "character limit") {
		t.Fatalf("oversized paste changed draft or lacked a warning: %q", got)
	}
	model, _ = m.Update(tea.WindowSizeMsg{Width: 42, Height: 11})
	m = model.(wishModel)
	if m.draft.body.Value() != "First line\nSecond line" || m.draft.body.Width() != 42 {
		t.Fatal("resize lost the draft or its width")
	}
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if model.(wishModel).draft != nil {
		t.Fatal("escaping did not dismiss the editor")
	}
}

func TestWishRejectsWriteAfterAccessChanges(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, notice string
		change       func(*testing.T, accessFixture, bool)
	}{
		{"board withdrawn", "unavailable", func(t *testing.T, f accessFixture, _ bool) {
			board, err := f.app.store.Board(t.Context(), f.boardID, f.owner)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.app.store.SaveBoard(t.Context(), f.owner.ID, board, nil, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"read only", "read-only", func(t *testing.T, f accessFixture, _ bool) {
			board, err := f.app.store.Board(t.Context(), f.boardID, f.owner)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.app.store.SaveBoard(t.Context(), f.owner.ID, board, map[int64]string{f.writer.ID: "read"}, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"archived", "archived", func(t *testing.T, f accessFixture, _ bool) {
			if err := f.app.store.ChangeBoard(t.Context(), f.owner.ID, f.boardID, 0, "archive", ""); err != nil {
				t.Fatal(err)
			}
		}},
		{"SSH key revoked", "", func(_ *testing.T, _ accessFixture, _ bool) {}},
		{"account suspended", "", func(t *testing.T, f accessFixture, _ bool) {
			if err := f.app.store.ChangeMember(t.Context(), f.owner.ID, f.writer.ID, 0, "suspend", "writer"); err != nil {
				t.Fatal(err)
			}
		}},
		{"write rolled back", "could not be confirmed", func(t *testing.T, f accessFixture, _ bool) {
			if _, err := f.app.store.db.Exec("CREATE TRIGGER reject_ssh_post BEFORE INSERT ON posts BEGIN SELECT RAISE(ABORT, 'injected post failure'); END"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, reply := range []bool{false, true} {
			label := "new thread"
			if reply {
				label = "reply"
			}
			t.Run(test.name+"/"+label, func(t *testing.T) {
				f := privateBoardFixture(t)
				var topicID int64
				if reply {
					topicID = f.topicID
				}
				m := wishFor(t, f.app, "writer", f.boardID, topicID)
				loaded := m.load()().(wishResult)
				if loaded.err != nil || !loaded.canPost {
					t.Fatalf("writer cannot begin in this fixture: %+v", loaded)
				}
				m.audience = loaded.audience
				model, _ := m.compose()
				m = model.(wishModel)
				m.draft.title.SetValue("A draft title")
				m.draft.body.SetValue("Do not publish this")
				test.change(t, f, reply)
				if test.name == "SSH key revoked" {
					m.account = func() (User, error) { return User{}, errors.New("key revoked") }
				}
				model, send := m.sendDraft()
				result := send().(wishPosted)
				if test.notice == "" {
					if !result.revoked {
						t.Fatal("unavailable account was allowed to post")
					}
				} else {
					if result.revoked || !strings.Contains(result.notice, test.notice) {
						t.Fatalf("unexpected failed post result: %+v", result)
					}
					updated, _ := model.Update(result)
					draft := updated.(wishModel).draft
					if draft == nil || draft.submitting || draft.body.Value() != "Do not publish this" {
						t.Fatal("a failed post lost the draft")
					}
				}
				count, err := f.app.store.BoardContents(t.Context(), f.boardID)
				if err != nil || count.Topics != 1 || count.Posts != 1 {
					t.Fatalf("rejected write was partly or fully persisted: %+v, %v", count, err)
				}
			})
		}
	}
}

func TestWishChangedAudienceMustBeReviewedBeforePublishing(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	app := f.app
	if err := app.store.SetMode(t.Context(), ModePrivate); err != nil {
		t.Fatal(err)
	}
	board, err := app.store.SaveBoard(t.Context(), f.owner.ID, Board{Name: "General", Category: "Open discussion"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := wishFor(t, app, "writer", board, 0)
	result := m.load()().(wishResult)
	if result.err != nil || result.audience != AudienceMembers {
		t.Fatalf("unexpected starting audience: %+v", result)
	}
	m.audience, m.audienceLabel = result.audience, result.audienceLabel
	model, _ := m.compose()
	m = model.(wishModel)
	m.draft.title.SetValue("A new conversation")
	m.draft.body.SetValue("Some text")
	if err := app.store.SetMode(t.Context(), ModeOpen); err != nil {
		t.Fatal(err)
	}
	model, cmd := m.sendDraft()
	posted := cmd().(wishPosted)
	if posted.topicID != 0 || !strings.Contains(posted.notice, "audience changed") {
		t.Fatalf("published with a changed audience: %+v", posted)
	}
	count, err := app.store.BoardContents(t.Context(), board)
	if err != nil || count.Topics != 0 || count.Posts != 0 {
		t.Fatalf("a rejected thread was persisted: %+v, %v", count, err)
	}
	model, _ = model.Update(posted)
	m = model.(wishModel)
	if !strings.Contains(m.View().Content, "Audience: Public") || m.draft.body.Value() != "Some text" {
		t.Fatal("the new audience and original draft should be visible before retrying")
	}
	_, cmd = m.sendDraft()
	posted = cmd().(wishPosted)
	topic, err := app.store.Topic(t.Context(), posted.topicID, nil)
	if posted.notice != "" || err != nil || topic.Audience != AudiencePublic {
		t.Fatalf("reviewed public post not visible: %+v, %v", posted, err)
	}
}

func TestWishReadOnlyAccountCannotOpenComposer(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	for _, topicID := range []int64{0, f.topicID} {
		m := wishFor(t, f.app, "reader", f.boardID, topicID)
		result := m.load()().(wishResult)
		if result.err != nil || result.canPost {
			t.Fatalf("reading should be available without granting write: %+v", result)
		}
		model, _ := m.Update(result)
		for _, key := range []rune{'a', 'n'} {
			next, cmd := model.Update(tea.KeyPressMsg{Code: key, Text: string(key)})
			if next.(wishModel).draft != nil || cmd != nil {
				t.Fatal("read-only board opened a composer")
			}
		}
	}
}
