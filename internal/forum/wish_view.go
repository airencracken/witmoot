//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

const wishPageSize = 20

type wishModel struct {
	app                                                 *App
	ctx                                                 context.Context
	account                                             func() (User, error)
	width, height                                       int
	boardID, topicID                                    int64
	boards                                              []Board
	mentions                                            []mention
	mentionsOpen                                        bool
	mentionIndex, mentionPage                           int
	topics                                              []Topic
	posts                                               []Post
	note                                                threadNote
	poll                                                *topicPoll
	event                                               *topicEvent
	timezone                                            *time.Location
	boardTitle, topicTitle                              string
	boardIndex, topicIndex, topicPage, postPage, scroll int
	more, loading                                       bool
	generation                                          uint64
	message                                             string
	notice                                              string
	targetPost                                          int64
	wrapped                                             []string
	targetLine                                          int
	audience                                            Audience
	audienceLabel                                       string
	canPost, archived                                   bool
	draft                                               *wishDraft
	images                                              *wishImagePanel
	profile                                             colorprofile.Profile
}

type wishResult struct {
	generation    uint64
	boards        []Board
	mentions      []mention
	topics        []Topic
	posts         []Post
	note          threadNote
	poll          *topicPoll
	event         *topicEvent
	timezone      *time.Location
	title         string
	audience      Audience
	audienceLabel string
	canPost       bool
	archived      bool
	more, revoked bool
	err           error
}

func (m wishModel) Init() tea.Cmd { return tea.Batch(m.load(), wishTick()) }

func (m wishModel) load() tea.Cmd {
	return func() tea.Msg {
		result := wishResult{generation: m.generation}
		user, err := m.account()
		if err != nil {
			result.revoked = true
			return result
		}
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		switch {
		case m.topicID != 0:
			topic, err := m.app.store.Topic(ctx, m.topicID, &user)
			if err != nil {
				result.err = err
				return result
			}
			result.title = topic.Title
			result.canPost = boardWriteError(topic.BoardAccess, topic.BoardArchived) == nil
			result.archived = topic.BoardArchived
			result.audienceLabel = topic.AudienceLabel()
			result.note, err = m.app.store.threadNote(ctx, topic, &user)
			if err != nil {
				result.err = err
				return result
			}
			result.timezone = displayTimezone(user.Timezone)
			if result.poll, err = m.app.store.poll(ctx, topic.ID, &user); err != nil {
				result.err = err
				return result
			}
			if result.event, err = m.app.store.event(ctx, topic.ID, &user); err != nil {
				result.err = err
				return result
			}
			result.posts, result.more, result.err = m.app.store.Posts(ctx, m.topicID, wishPageSize, m.postPage*wishPageSize, &user)
			if result.err == nil && m.app.vault != nil {
				result.err = m.app.store.PostImages(ctx, result.posts)
			}
			// Showing a post is reading the mentions in it, as in the browser.
			if result.err == nil {
				result.err = m.app.store.markMentionsRead(ctx, &user, postIDs(result.posts))
			}
		case m.mentionsOpen:
			result.timezone = displayTimezone(user.Timezone)
			result.mentions, result.more, result.err = m.app.store.mentions(ctx, &user, wishPageSize, m.mentionPage*wishPageSize)
		case m.boardID != 0:
			board, err := m.app.store.Board(ctx, m.boardID, &user)
			if err != nil {
				result.err = err
				return result
			}
			result.title = board.Name
			result.canPost = boardWriteError(board.Access, board.Archived) == nil
			result.archived = board.Archived
			mode, err := m.app.store.Mode(ctx)
			if err != nil {
				result.err = err
				return result
			}
			result.audience = board.Audience(mode)
			result.audienceLabel = boardAudienceLabel(board, result.audience)
			result.topics, result.more, result.err = m.app.store.Topics(ctx, m.boardID, "", wishPageSize, m.topicPage*wishPageSize, &user)
		default:
			result.boards, result.err = m.app.store.Boards(ctx, &user)
		}
		return result
	}
}

func (m wishModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case tea.WindowSizeMsg:
		changed := m.width != msg.Width
		m.width, m.height = msg.Width, msg.Height
		if changed && m.wrapped != nil {
			m.wrapThread()
		}
		m.scroll = min(m.scroll, m.lastLine())
		if m.draft != nil {
			m.draft.resize(m.width, m.height)
		}
	case tea.ColorProfileMsg:
		m.profile = msg.Profile
	case wishCheck:
		user, err := m.account()
		if err != nil {
			return m, tea.Quit
		}
		if m.images != nil && m.images.id != 0 && !m.images.loading {
			if _, err := m.app.store.Attachment(m.ctx, m.images.id, &user); err != nil {
				m.images.result = wishImageResult{}
			}
		}
		return m, wishTick()
	case wishPosted:
		if msg.revoked {
			return m, tea.Quit
		}
		if m.draft == nil || !m.draft.submitting {
			return m, nil
		}
		if msg.notice != "" {
			m.draft.submitting, m.draft.notice = false, msg.notice
			if msg.audience != "" {
				m.draft.audience, m.draft.audienceLabel = msg.audience, msg.audienceLabel
			}
			return m, nil
		}
		m.draft = nil
		m.topicID, m.postPage, m.targetPost = msg.topicID, msg.postPage, msg.postID
		m.generation++
		m.canPost = false
		m.loading, m.scroll, m.message, m.notice = true, 0, "", "Posted."
		return m, m.load()
	case wishImageResult:
		if msg.revoked {
			return m, tea.Quit
		}
		if m.images != nil && msg.generation == m.generation {
			m.images.loading, m.images.cancel, m.images.result = false, nil, msg
		}
	case wishResult:
		if msg.revoked {
			return m, tea.Quit
		}
		if msg.generation != m.generation {
			return m, nil
		}
		m.loading = false
		m.wrapped, m.targetLine = nil, 0
		m.canPost = msg.canPost && msg.err == nil
		m.audience, m.audienceLabel = msg.audience, msg.audienceLabel
		m.archived = msg.archived && msg.err == nil
		if msg.err != nil {
			m.message = "This view is unavailable. Press Esc to go back."
			m.posts, m.topics, m.boards, m.mentions = nil, nil, nil, nil
			m.note = threadNote{}
			m.poll, m.event = nil, nil
			m.topicTitle, m.boardTitle = "", ""
			return m, nil
		}
		m.more = msg.more
		switch {
		case m.topicID != 0:
			m.posts, m.topicTitle, m.note = msg.posts, msg.title, msg.note
			m.poll, m.event, m.timezone = msg.poll, msg.event, msg.timezone
			m.wrapThread()
		case m.mentionsOpen:
			m.mentions, m.timezone = msg.mentions, msg.timezone
			m.mentionIndex = min(m.mentionIndex, max(0, len(m.mentions)-1))
		case m.boardID != 0:
			m.topics, m.boardTitle = msg.topics, msg.title
			m.topicIndex = min(m.topicIndex, max(0, len(m.topics)-1))
		default:
			m.boards = msg.boards
			m.boardIndex = min(m.boardIndex, max(0, len(m.boards)-1))
		}
	case tea.KeyPressMsg:
		key := msg.String()
		if key == "ctrl+c" {
			return m, tea.Quit
		}
		if m.draft != nil {
			return m.updateDraft(msg)
		}
		if key == "q" {
			return m, tea.Quit
		}
		if m.images != nil {
			return m.updateImagePanel(key)
		}
		if m.loading && key != "esc" {
			return m, nil
		}
		switch key {
		case "m":
			if m.boardID != 0 || m.topicID != 0 || m.mentionsOpen {
				return m, nil
			}
			m.mentionsOpen, m.mentionIndex, m.mentionPage = true, 0, 0
		case "n":
			if m.boardID != 0 && m.topicID == 0 && m.canPost {
				return m.compose()
			}
			return m, nil
		case "a":
			if m.topicID != 0 && m.canPost {
				return m.compose()
			}
			return m, nil
		case "i":
			if m.topicID != 0 && len(m.attachments()) > 0 {
				m.images = &wishImagePanel{}
			}
			return m, nil
		case "esc", "left":
			if m.topicID != 0 {
				m.topicID = 0
			} else if m.mentionsOpen {
				m.mentionsOpen = false
			} else if m.boardID != 0 {
				m.boardID = 0
			} else {
				return m, nil
			}
		case "enter", "right":
			if m.topicID != 0 {
				return m, nil
			}
			if m.mentionsOpen && len(m.mentions) > 0 {
				post := m.mentions[m.mentionIndex].Post
				m.topicID, m.postPage = post.TopicID, (post.Number-1)/wishPageSize
				m.generation++
				m.canPost = false
				m.loading, m.scroll, m.message, m.notice = true, 0, "", ""
				m.targetPost = post.ID
				return m, m.load()
			} else if m.mentionsOpen {
				return m, nil
			}
			if m.boardID != 0 && len(m.topics) > 0 {
				m.topicID, m.postPage = m.topics[m.topicIndex].ID, 0
			} else if m.boardID == 0 && len(m.boards) > 0 {
				m.boardID, m.topicPage, m.topicIndex = m.boards[m.boardIndex].ID, 0, 0
			} else {
				return m, nil
			}
		case "j", "down", "k", "up", "home", "end", "space", " ", "backspace":
			m.move(key)
			return m, nil
		case "pgup", "pgdown":
			if m.boardID == 0 && m.topicID == 0 && !m.mentionsOpen {
				return m, nil
			}
			page := &m.topicPage
			switch {
			case m.topicID != 0:
				page = &m.postPage
			case m.mentionsOpen:
				page = &m.mentionPage
			}
			if key == "pgdown" && m.more {
				(*page)++
			} else if key == "pgup" && *page > 0 {
				(*page)--
			} else {
				return m, nil
			}
			if m.topicID == 0 {
				m.topicIndex, m.mentionIndex = 0, 0
			}
		case "r":
		default:
			return m, nil
		}
		m.generation++
		m.canPost = false
		m.loading, m.scroll, m.targetPost, m.message, m.notice = true, 0, 0, "", ""
		return m, m.load()
	default:
		if m.draft != nil {
			return m.updateDraft(msg)
		}
	}
	return m, nil
}

func (m wishModel) View() tea.View {
	width, height := max(1, min(m.width, 240)), max(1, min(m.height, 200))
	if m.draft != nil {
		return m.draftView(width, height)
	}
	if m.images != nil {
		return m.imageView(width, height)
	}
	title, help := "Witmoot  /  Boards", "j/k: move  Enter: board  m: mentions  r: refresh  q: quit"
	switch {
	case m.topicID != 0:
		title = "Witmoot  /  " + wishText(m.topicTitle, false)
		help = fmt.Sprintf("Page %d  j/k: scroll  Space: more  PgUp/PgDn: page  Esc: back", m.postPage+1)
		if !m.loading && len(m.attachments()) > 0 {
			help = "i: images  " + help
		}
		if m.canPost {
			help = "a: reply  " + help
		}
	case m.mentionsOpen:
		title = "Witmoot  /  Mentions"
		help = fmt.Sprintf("Page %d  j/k: move  Enter: open  PgUp/PgDn: page  Esc: back", m.mentionPage+1)
	case m.boardID != 0:
		title = "Witmoot  /  " + wishText(m.boardTitle, false)
		help = fmt.Sprintf("Page %d  j/k: move  Enter: thread  PgUp/PgDn: page  Esc: back", m.topicPage+1)
		if m.canPost {
			help = "n: new thread  " + help
		}
	}
	room := max(0, height-m.viewRows())
	var content []string
	switch {
	case m.loading:
		content = []string{"Loading..."}
	case m.message != "":
		content = []string{m.message}
	case m.topicID != 0:
		lines, target := m.wrapped, m.targetLine
		if lines == nil {
			lines, target = m.threadLines(width)
		}
		start := min(max(m.scroll, target), max(0, len(lines)-room))
		if last := len(lines) - room; last > 0 && room > 0 {
			help = fmt.Sprintf("%3d%%  %s", start*100/last, help)
		}
		content = lines[start:]
	case m.mentionsOpen:
		page := Page{timezone: m.timezone}
		start := max(0, m.mentionIndex-room+1)
		for i, item := range m.mentions[min(start, len(m.mentions)):] {
			state := "    "
			if item.Unread {
				state = "new "
			}
			line := fmt.Sprintf("%s%s  %s in %s  %s", state, wishText(item.Post.Topic.Title, false), wishText(item.Post.Author, false), wishText(item.Post.Topic.BoardName, false), page.Stamp(item.Post.CreatedAt))
			content = append(content, wishSelection(i+start == m.mentionIndex, line))
		}
		if len(m.mentions) == 0 {
			content = []string{"No one has mentioned you yet."}
		}
	case m.boardID != 0:
		if m.archived {
			content = append(content, wishArchived)
			room--
		}
		start := max(0, m.topicIndex-room+1)
		for i, topic := range m.topics[min(start, len(m.topics)):] {
			content = append(content, wishSelection(i+start == m.topicIndex, wishText(topic.Title, false)))
		}
	default:
		start := max(0, m.boardIndex-room+1)
		for i, board := range m.boards[min(start, len(m.boards)):] {
			name := wishText(board.Name, false)
			if board.Archived {
				name += " (archived)"
			}
			content = append(content, wishSelection(i+start == m.boardIndex, name))
		}
	}
	if m.notice != "" {
		content = append([]string{m.notice}, content...)
	}
	return wishView(title, help, content, width, height)
}

func (m wishModel) viewRows() int {
	if m.notice != "" {
		return 3
	}
	return 2
}

func (m *wishModel) wrapThread() {
	m.wrapped, m.targetLine = m.threadLines(max(1, min(m.width, 240)))
}

func (m wishModel) lastLine() int {
	return max(0, len(m.wrapped)-max(1, min(m.height, 200)-m.viewRows()))
}

func (m *wishModel) move(key string) {
	var pos *int
	var last int
	switch {
	case m.topicID != 0:
		if m.wrapped == nil {
			m.wrapThread()
		}
		last = m.lastLine()
		m.scroll = min(max(m.scroll, m.targetLine), last)
		m.targetPost, m.targetLine = 0, 0
		pos = &m.scroll
	case m.mentionsOpen:
		pos, last = &m.mentionIndex, len(m.mentions)-1
	case m.boardID != 0:
		pos, last = &m.topicIndex, len(m.topics)-1
	default:
		pos, last = &m.boardIndex, len(m.boards)-1
	}
	step := 1
	switch key {
	case "home":
		*pos = 0
		return
	case "end":
		*pos = max(0, last)
		return
	case "k", "up":
		step = -1
	case "space", " ", "backspace":
		if m.topicID == 0 {
			return
		}
		step = max(1, min(m.height, 200)-m.viewRows()-1)
		if key == "backspace" {
			step = -step
		}
	}
	*pos = max(0, min(last, *pos+step))
}

// wishArchived matches the browser's notice on an archived board.
const wishArchived = "Archived board. You can read its conversations, but posting and editing are paused until an owner restores it."

func (m wishModel) threadLines(width int) ([]string, int) {
	var lines []string
	if m.archived {
		lines = strings.Split(ansi.Hardwrap(wishArchived+"\n", width, true), "\n")
	}
	stamp := (Page{timezone: m.timezone}).Stamp
	if m.note.Body != "" {
		text := "Thread note\n" + wishText(m.note.Body, true) + "\n"
		if len(m.note.Posts) > 0 {
			text += "Supporting posts"
			for _, post := range m.note.Posts {
				text += fmt.Sprintf(" #%d", post.Number)
			}
			text += "\n"
		}
		lines = append(lines, strings.Split(ansi.Hardwrap(text, width, true), "\n")...)
	}
	if extras := wishExtras(m.event, m.poll, m.timezone); extras != "" {
		lines = append(lines, strings.Split(ansi.Hardwrap(extras, width, true), "\n")...)
	}
	target := 0
	for _, post := range m.posts {
		if post.ID == m.targetPost {
			target = len(lines)
		}
		// Times use the member's display time zone, as in the browser.
		header := fmt.Sprintf("#%d  %s  %s", post.Number, wishText(post.Author, false), stamp(post.CreatedAt))
		if post.EditedAt > 0 {
			header += "  (edited " + stamp(post.EditedAt) + ")"
		}
		if !post.Removed && len(post.Images) > 0 {
			header += fmt.Sprintf("  [%d image(s)]", len(post.Images))
		}
		text := header + "\n" + wishText(postBody(post.Body, post.Removed, post.Author), true) + "\n"
		lines = append(lines, strings.Split(ansi.Hardwrap(text, width, true), "\n")...)
	}
	return lines, target
}

func wishView(title, help string, content []string, width, height int) tea.View {
	if len(content) == 0 {
		content = []string{"Nothing to show."}
	}
	room := max(0, height-2)
	lines := []string{lipgloss.NewStyle().Bold(true).Render(ansi.Truncate(title, width, ""))}
	for _, line := range content[:min(len(content), room)] {
		lines = append(lines, ansi.Truncate(line, width, ""))
	}
	if height > 1 {
		lines = append(lines, ansi.Truncate(help, width, ""))
	}
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	return view
}

func wishSelection(selected bool, title string) string {
	if selected {
		return "> " + title
	}
	return "  " + title
}

// wishExtras describes a conversation's event and poll as plain text. Voting
// and answering stay in the browser, where the forms are.
func wishExtras(event *topicEvent, poll *topicPoll, location *time.Location) string {
	stamp := (Page{timezone: location}).Stamp // A nil location shows UTC.
	var text strings.Builder
	if event != nil {
		text.WriteString("Who's coming: " + stamp(event.StartsAt))
		if event.Place != "" {
			text.WriteString(" at " + wishText(event.Place, false))
		}
		text.WriteString("\n" + event.Headcount() + "\n")
		if event.Mine != "" {
			text.WriteString("Your answer: " + event.MyAnswer() + "\n")
		}
		for _, group := range []struct {
			label   string
			answers []eventResponse
		}{{"Coming", event.Yes}, {"Maybe", event.Maybe}, {"Not coming", event.No}} {
			if len(group.answers) > 0 {
				text.WriteString("  " + group.label + ": " + wishText(event.Names(group.answers), false) + "\n")
			}
		}
		switch {
		case event.Closed:
			text.WriteString("Answers are closed.\n")
		case event.RespondBy > 0:
			text.WriteString("Respond by " + stamp(event.RespondBy) + " in the browser.\n")
		default:
			text.WriteString("Answer in the browser.\n")
		}
		text.WriteString("\n")
	}
	if poll != nil {
		kind := "one answer"
		if poll.Multiple {
			kind = "any number of answers"
		}
		fmt.Fprintf(&text, "Poll: %s (%s)\n", wishText(poll.Question, false), kind)
		people := "people have"
		if poll.Voters == 1 {
			people = "person has"
		}
		fmt.Fprintf(&text, "%d %s voted\n", poll.Voters, people)
		for _, choice := range poll.Choices {
			votes := "votes"
			if choice.Votes == 1 {
				votes = "vote"
			}
			line := fmt.Sprintf("  %s: %d %s, %d%%", wishText(choice.Label, false), choice.Votes, votes, choice.Percent)
			if choice.Selected {
				line += " (your vote)"
			}
			if len(choice.Voters) > 0 {
				line += " (" + wishText(choice.VoterList(), false) + ")"
			}
			text.WriteString(line + "\n")
		}
		switch {
		case poll.Closed:
			text.WriteString("Poll closed. ")
		case poll.ClosesAt > 0:
			text.WriteString("Closes " + stamp(poll.ClosesAt) + ". Vote in the browser. ")
		default:
			text.WriteString("Vote in the browser. ")
		}
		text.WriteString("Votes are not anonymous.\n\n")
	}
	return text.String()
}
