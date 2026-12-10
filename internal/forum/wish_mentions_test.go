//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func wishKey(m wishModel, key string) (wishModel, tea.Cmd) {
	var msg tea.KeyPressMsg
	switch key {
	case "enter":
		msg = tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		msg = tea.KeyPressMsg{Code: tea.KeyEscape}
	default:
		msg = tea.KeyPressMsg{Code: rune(key[0]), Text: key}
	}
	updated, cmd := m.Update(msg)
	return updated.(wishModel), cmd
}

// wishSettle runs a load command and applies its result.
func wishSettle(t *testing.T, m wishModel, cmd tea.Cmd) wishModel {
	t.Helper()
	if cmd == nil {
		t.Fatal("no load was started")
	}
	updated, _ := m.Update(cmd())
	return updated.(wishModel)
}

func TestWishMentionsListOpensAndReadsThePost(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s, ctx := f.app.store, t.Context()
	id, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Your turn @reader")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "Not you @outsider"); err != nil {
		t.Fatal(err)
	}
	account := func(name string) func() (User, error) {
		return func() (User, error) { return f.app.wishAccount(ctx, name) }
	}
	m := wishModel{app: f.app, ctx: ctx, width: 160, height: 40, account: account("reader"), loading: true}
	m = wishSettle(t, m, m.load())
	if view := m.View().Content; !strings.Contains(view, "m: mentions") {
		t.Fatalf("the board list does not offer mentions:\n%s", view)
	}
	m, cmd := wishKey(m, "m")
	m = wishSettle(t, m, cmd)
	view := m.View().Content
	if !strings.Contains(view, "Witmoot  /  Mentions") || !strings.Contains(view, "> new Secret party plans  writer in Hidden planning room") {
		t.Fatalf("mentions view:\n%s", view)
	}
	m, cmd = wishKey(m, "enter")
	m = wishSettle(t, m, cmd)
	if m.topicID != f.topicID || m.targetPost != id || !strings.Contains(m.View().Content, "Your turn @reader") {
		t.Fatalf("Enter did not open the mentioned post:\n%s", m.View().Content)
	}
	if n, err := s.unreadMentions(ctx, f.reader); err != nil || n != 0 {
		t.Fatalf("opening the post left %d mentions unread: %v", n, err)
	}
	m, cmd = wishKey(m, "esc")
	m = wishSettle(t, m, cmd)
	if !strings.Contains(m.View().Content, "    Secret party plans") || strings.Contains(m.View().Content, "new Secret") {
		t.Fatalf("Esc did not return to a read mention:\n%s", m.View().Content)
	}
	m, cmd = wishKey(m, "esc")
	m = wishSettle(t, m, cmd)
	if m.mentionsOpen || !strings.Contains(m.View().Content, "Witmoot  /  Boards") {
		t.Fatal("Esc did not return to the boards")
	}
	// Someone who cannot read the conversation sees nothing of it.
	other := wishModel{app: f.app, ctx: ctx, width: 160, height: 40, account: account("outsider"), loading: true}
	other = wishSettle(t, other, other.load())
	other, cmd = wishKey(other, "m")
	other = wishSettle(t, other, cmd)
	if view := other.View().Content; strings.Contains(view, "Secret") || !strings.Contains(view, "No one has mentioned you yet.") {
		t.Fatalf("an outsider's mentions:\n%s", view)
	}
	if text := wishText("\x1b[31mred", false); strings.Contains(text, "\x1b") {
		t.Fatal("terminal controls survive")
	}
}
