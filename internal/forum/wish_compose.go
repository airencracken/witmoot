//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

type wishDraft struct {
	title textinput.Model
	body  textarea.Model

	audience      Audience
	audienceLabel string
	editingTitle  bool
	submitting    bool
	notice        string
}

type wishPosted struct {
	topicID, postID int64
	postPage        int
	audience        Audience
	audienceLabel   string
	notice          string
	revoked         bool
}

func boardAudienceLabel(board Board, audience Audience) string {
	if board.Restricted && audience != AudienceOwners {
		return "Selected board members"
	}
	return audience.Label()
}

func (m wishModel) compose() (tea.Model, tea.Cmd) {
	draft := &wishDraft{audience: m.audience, audienceLabel: m.audienceLabel}
	draft.title = textinput.New()
	draft.title.Prompt = "Title> "
	draft.title.CharLimit = topicTitleLimit
	draft.title.KeyMap.Paste.SetEnabled(false)
	draft.body = textarea.New()
	draft.body.Prompt = ""
	draft.body.Placeholder = "Write your message"
	draft.body.ShowLineNumbers = false
	draft.body.CharLimit = postBodyLimit
	draft.body.KeyMap.Paste.SetEnabled(false)
	m.draft = draft
	draft.resize(m.width, m.height)
	// Pick up the draft saved in the browser or an earlier session.
	if user, err := m.account(); err == nil {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		saved, err := m.app.store.loadDraft(ctx, &user, m.draftTarget())
		cancel()
		if err == nil && saved.UpdatedAt != 0 {
			draft.title.SetValue(saved.Title)
			draft.body.SetValue(saved.Body)
			draft.notice = "Restored your saved draft."
		}
	}
	if m.topicID == 0 {
		draft.editingTitle = true
		return m, draft.title.Focus()
	}
	return m, draft.body.Focus()
}

func (m wishModel) draftTarget() draftTarget {
	if m.topicID != 0 {
		return draftTarget{topic: m.topicID}
	}
	return draftTarget{board: m.boardID}
}

// keepDraft saves what was typed when the editor closes, as the browser
// saves as you type, and returns a line for the view. Emptying the editor
// discards the draft.
func (m wishModel) keepDraft(title, body string) string {
	user, err := m.account()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	switch err := m.app.store.saveDraft(ctx, user, m.draftTarget(), title, body); {
	case err != nil:
		return "Your draft could not be saved."
	case strings.TrimSpace(title) == "" && strings.TrimSpace(body) == "":
		return ""
	}
	return "Draft saved. Only you can see it, and it is kept for 30 days."
}

func (d *wishDraft) resize(width, height int) {
	width = max(1, min(width, 240))
	d.title.SetWidth(max(1, width-len(d.title.Prompt)))
	d.body.SetWidth(width)
	d.body.SetHeight(max(1, min(height-5, 24)))
}

func (m wishModel) updateDraft(msg tea.Msg) (tea.Model, tea.Cmd) {
	d := m.draft
	if d.submitting {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			m.notice = m.keepDraft(d.title.Value(), d.body.Value())
			m.draft = nil
			return m, nil
		case "f2", "ctrl+s":
			return m.sendDraft()
		case "tab", "shift+tab", "enter":
			if m.topicID != 0 || msg.String() == "enter" && !d.editingTitle {
				break
			}
			d.editingTitle = !d.editingTitle
			if d.editingTitle {
				d.body.Blur()
				return m, d.title.Focus()
			}
			d.title.Blur()
			return m, d.body.Focus()
		}
		key := msg.Key()
		if key.Text != "" {
			key.Text = wishText(key.Text, false)
			if key.Text == "" {
				return m, nil
			}
			return m.editDraft(tea.KeyPressMsg(key))
		}
	case tea.PasteMsg:
		limit, existing := postBodyLimit, d.body.Value()
		if d.editingTitle {
			limit, existing = topicTitleLimit, d.title.Value()
		}
		if len(msg.Content) > 4*limit || !utf8.ValidString(msg.Content) {
			d.notice = "This paste is too large or contains invalid text."
			return m, nil
		}
		raw := strings.ReplaceAll(msg.Content, "\r\n", "\n")
		clean := wishText(strings.ReplaceAll(raw, "\r", "\n"), !d.editingTitle)
		if utf8.RuneCountInString(clean)+utf8.RuneCountInString(existing) > limit {
			d.notice = "This paste would exceed the field's character limit."
			return m, nil
		}
		return m.editDraft(tea.PasteMsg{Content: clean})
	}
	return m.editDraft(msg)
}

func (m wishModel) editDraft(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	if m.draft.editingTitle {
		m.draft.title, cmd = m.draft.title.Update(msg)
	} else {
		m.draft.body, cmd = m.draft.body.Update(msg)
	}
	return m, cmd
}

func (m wishModel) sendDraft() (tea.Model, tea.Cmd) {
	d := m.draft
	title, body := strings.TrimSpace(d.title.Value()), strings.TrimSpace(d.body.Value())
	problem := replyTextProblem(body)
	if m.topicID == 0 {
		problem = topicTextProblem(title, body)
	}
	if problem != "" {
		d.notice = problem
		return m, nil
	}
	d.submitting, d.notice = true, "Posting..."
	topic, board, audience := m.topicID, m.boardID, d.audience
	return m, func() tea.Msg {
		user, err := m.account()
		if err != nil {
			return wishPosted{revoked: true}
		}
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()

		if topic == 0 {
			id, err := m.app.store.CreateTopic(ctx, board, user.ID, title, body, audience)
			if errors.Is(err, errAudienceChanged) {
				if current, mode, check := boardForWriter(ctx, m.app.store.db, board, user.ID); check == nil {
					newAudience := current.Audience(mode)
					return wishPosted{audience: newAudience, audienceLabel: boardAudienceLabel(current, newAudience),
						notice: "The audience changed. Review who can read this thread, then post again."}
				}
			}
			notice := wishPostProblem(err)
			if err != nil && m.app.store.saveDraft(ctx, user, draftTarget{board: board}, title, body) == nil {
				notice += " Your text is saved as a draft."
			}
			return wishPosted{topicID: id, notice: notice}
		}
		id, count, err := m.app.store.Reply(ctx, topic, user.ID, body)
		if err != nil {
			notice := wishPostProblem(err)
			if m.app.store.saveDraft(ctx, user, draftTarget{topic: topic}, "", body) == nil {
				notice += " Your text is saved as a draft."
			}
			return wishPosted{notice: notice}
		}
		return wishPosted{topicID: topic, postID: id, postPage: (count - 1) / wishPageSize}
	}
}

func wishPostProblem(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errReadOnly), errors.Is(err, errArchived), errors.Is(err, errAudienceChanged), errors.Is(err, errPersonal):
		return err.Error()
	case errors.Is(err, sql.ErrNoRows):
		return "This conversation or board is unavailable."
	default:
		return "Your post could not be confirmed. Refresh the thread or board before trying again."
	}
}

func (m wishModel) draftView(width, height int) tea.View {
	d := m.draft
	title, help := "Witmoot  /  Reply to "+wishText(m.topicTitle, false), "F2 or Ctrl+S: post  Esc: cancel"
	lines := []string{"Audience: " + d.audienceLabel}
	if d.notice != "" {
		lines = append(lines, d.notice)
	}
	if m.topicID == 0 {
		title, help = "Witmoot  /  New thread in "+wishText(m.boardTitle, false), "F2 or Ctrl+S: post  Esc: cancel  Tab: switch fields"
		if height >= 6 || d.editingTitle {
			lines = append(lines, d.title.View())
		}
	}
	lines = append(lines, strings.Split(d.body.View(), "\n")...)
	return wishView(title, help, lines, width, height)
}
