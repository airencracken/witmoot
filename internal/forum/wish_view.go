// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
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
	topics                                              []Topic
	posts                                               []Post
	boardTitle, topicTitle                              string
	boardIndex, topicIndex, topicPage, postPage, scroll int
	more, loading                                       bool
	generation                                          uint64
	message                                             string
}

type wishResult struct {
	generation    uint64
	boards        []Board
	topics        []Topic
	posts         []Post
	title         string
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
			result.posts, result.more, result.err = m.app.store.Posts(ctx, m.topicID, wishPageSize, m.postPage*wishPageSize, &user)
		case m.boardID != 0:
			board, err := m.app.store.Board(ctx, m.boardID, &user)
			if err != nil {
				result.err = err
				return result
			}
			result.title = board.Name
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
		m.width, m.height = msg.Width, msg.Height
	case wishCheck:
		if _, err := m.account(); err != nil {
			return m, tea.Quit
		}
		return m, wishTick()
	case wishResult:
		if msg.revoked {
			return m, tea.Quit
		}
		if msg.generation != m.generation {
			return m, nil
		}
		m.loading = false
		if msg.err != nil {
			m.message = "This view is unavailable. Press Esc to go back."
			m.posts, m.topics, m.boards = nil, nil, nil
			m.topicTitle, m.boardTitle = "", ""
			return m, nil
		}
		m.more = msg.more
		switch {
		case m.topicID != 0:
			m.posts, m.topicTitle = msg.posts, msg.title
		case m.boardID != 0:
			m.topics, m.boardTitle = msg.topics, msg.title
			m.topicIndex = min(m.topicIndex, max(0, len(m.topics)-1))
		default:
			m.boards = msg.boards
			m.boardIndex = min(m.boardIndex, max(0, len(m.boards)-1))
		}
	case tea.KeyPressMsg:
		key := msg.String()
		if key == "q" || key == "ctrl+c" {
			return m, tea.Quit
		}
		if m.loading && key != "esc" {
			return m, nil
		}
		switch key {
		case "esc", "left":
			if m.topicID != 0 {
				m.topicID = 0
			} else if m.boardID != 0 {
				m.boardID = 0
			} else {
				return m, nil
			}
		case "enter", "right":
			if m.topicID != 0 {
				return m, nil
			}
			if m.boardID != 0 && len(m.topics) > 0 {
				m.topicID, m.postPage = m.topics[m.topicIndex].ID, 0
			} else if m.boardID == 0 && len(m.boards) > 0 {
				m.boardID, m.topicPage, m.topicIndex = m.boards[m.boardIndex].ID, 0, 0
			} else {
				return m, nil
			}
		case "j", "down", "k", "up":
			step := 1
			if key == "k" || key == "up" {
				step = -1
			}
			switch {
			case m.topicID != 0:
				m.scroll = max(0, m.scroll+step)
			case m.boardID != 0:
				m.topicIndex = max(0, min(len(m.topics)-1, m.topicIndex+step))
			default:
				m.boardIndex = max(0, min(len(m.boards)-1, m.boardIndex+step))
			}
			return m, nil
		case "pgup", "pgdown":
			if m.boardID == 0 {
				return m, nil
			}
			page := &m.topicPage
			if m.topicID != 0 {
				page = &m.postPage
			}
			if key == "pgdown" && m.more {
				(*page)++
			} else if key == "pgup" && *page > 0 {
				(*page)--
			} else {
				return m, nil
			}
			if m.topicID == 0 {
				m.topicIndex = 0
			}
		case "r":
		default:
			return m, nil
		}
		m.generation++
		m.loading, m.scroll, m.message = true, 0, ""
		return m, m.load()
	}
	return m, nil
}

func (m wishModel) View() tea.View {
	width, height := max(1, min(m.width, 240)), max(1, min(m.height, 200))
	title, help := "Witmoot  /  Boards", "j/k: move  Enter: board  r: refresh  q: quit"
	switch {
	case m.topicID != 0:
		title = "Witmoot  /  " + wishText(m.topicTitle, false)
		help = fmt.Sprintf("Page %d  j/k: scroll  PgUp/PgDn: page  Esc: back  q: quit", m.postPage+1)
	case m.boardID != 0:
		title = "Witmoot  /  " + wishText(m.boardTitle, false)
		help = fmt.Sprintf("Page %d  j/k: move  Enter: thread  PgUp/PgDn: page  Esc: back  q: quit", m.topicPage+1)
	}
	room := max(0, height-2)
	var content []string
	switch {
	case m.loading:
		content = []string{"Loading..."}
	case m.message != "":
		content = []string{m.message}
	case m.topicID != 0:
		var body strings.Builder
		for _, post := range m.posts {
			text := wishText(postBody(post.Body, post.Removed, post.Author), true)
			fmt.Fprintf(&body, "#%d  %s\n%s\n\n", post.Number, wishText(post.Author, false), text)
		}
		lines := strings.Split(ansi.Hardwrap(body.String(), width, true), "\n")
		start := min(m.scroll, max(0, len(lines)-room))
		content = lines[start:]
	case m.boardID != 0:
		start := max(0, m.topicIndex-room+1)
		for i, topic := range m.topics[min(start, len(m.topics)):] {
			content = append(content, wishSelection(i+start == m.topicIndex, wishText(topic.Title, false)))
		}
	default:
		start := max(0, m.boardIndex-room+1)
		for i, board := range m.boards[min(start, len(m.boards)):] {
			content = append(content, wishSelection(i+start == m.boardIndex, wishText(board.Name, false)))
		}
	}
	if len(content) == 0 {
		content = []string{"Nothing to show."}
	}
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
