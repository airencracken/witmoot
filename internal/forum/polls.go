// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/airencracken/comfylib/navigation"
)

type pollDraft struct {
	Question string
	Options  string
}

type pollSpec struct {
	Question string
	Choices  []string
}

type pollChoice struct {
	Position int
	Label    string
	Votes    int
	Selected bool
}

type topicPoll struct {
	Question string
	Closed   bool
	CanClose bool
	Choices  []pollChoice
	Total    int
}

var errPollClosed = errors.New("This poll is closed.")

func parsePoll(draft pollDraft) (*pollSpec, error) {
	question, options := strings.TrimSpace(draft.Question), strings.TrimSpace(draft.Options)
	if question == "" && options == "" {
		return nil, nil
	}
	if !validPollLine(question, 160) {
		return nil, errors.New("Give the poll a question of up to 160 characters.")
	}
	poll := &pollSpec{Question: question}
	for line := range strings.SplitSeq(options, "\n") {
		choice := strings.TrimSpace(line)
		if choice == "" {
			continue
		}
		if !validPollLine(choice, 120) || len(poll.Choices) == 8 {
			return nil, errors.New("Use two to eight choices of up to 120 characters each.")
		}
		for _, prior := range poll.Choices {
			if strings.EqualFold(prior, choice) {
				return nil, errors.New("Each choice in a poll must be different.")
			}
		}
		poll.Choices = append(poll.Choices, choice)
	}
	if len(poll.Choices) < 2 {
		return nil, errors.New("Add at least two choices to the poll.")
	}
	return poll, nil
}

func validPollLine(text string, limit int) bool {
	return validText(text, 1, limit) && !strings.ContainsFunc(text, unicode.IsControl)
}

func addTopicPoll(ctx context.Context, tx *sql.Tx, topicID, postID int64, spec *pollSpec) error {
	if spec == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO topic_polls(topic_id,post_id,question) VALUES(?,?,?)", topicID, postID, spec.Question); err != nil {
		return err
	}
	for i, choice := range spec.Choices {
		if _, err := tx.ExecContext(ctx, "INSERT INTO poll_choices VALUES(?,?,?)", topicID, i+1, choice); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) poll(ctx context.Context, id int64, reader *User) (*topicPoll, error) {
	readerID := int64(0)
	if reader != nil {
		readerID = reader.ID
	}
	rows, err := s.db.QueryContext(ctx, visibleTopics+`
SELECT p.question,p.closed,post.author_id,c.position,c.label,count(v.user_id),
       coalesce(max(v.user_id=?),0)
FROM visible_topics t JOIN topic_polls p ON p.topic_id=t.id
JOIN posts post ON post.id=p.post_id
JOIN poll_choices c ON c.topic_id=p.topic_id
LEFT JOIN poll_votes v ON v.topic_id=c.topic_id AND v.choice=c.position
WHERE t.id=? AND NOT post.removed
GROUP BY c.position ORDER BY c.position`, append(readerArgs(reader), readerID, id)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	poll := &topicPoll{}
	for rows.Next() {
		var author int64
		var choice pollChoice
		if err := rows.Scan(&poll.Question, &poll.Closed, &author, &choice.Position, &choice.Label, &choice.Votes, &choice.Selected); err != nil {
			return nil, err
		}
		poll.CanClose = reader != nil && (reader.ID == author || reader.Role == "owner")
		poll.Choices = append(poll.Choices, choice)
		poll.Total += choice.Votes
	}
	if len(poll.Choices) == 0 {
		return nil, rows.Err()
	}
	return poll, rows.Err()
}

func (s *Store) changePoll(ctx context.Context, topic, actor int64, choice int, closePoll bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := canWrite(ctx, tx, actor); err != nil {
		return err
	}
	user := User{ID: actor}
	if err := tx.QueryRowContext(ctx, "SELECT role FROM users WHERE id=?", actor).Scan(&user.Role); err != nil {
		return err
	}
	t, err := readTopic(ctx, tx, topic, &user)
	if err != nil {
		return err
	}
	if err := boardWriteError(t.BoardAccess, t.BoardArchived); err != nil {
		return err
	}
	var closed bool
	var author int64
	if err := tx.QueryRowContext(ctx, "SELECT p.closed,post.author_id FROM topic_polls p JOIN posts post ON post.id=p.post_id WHERE p.topic_id=? AND NOT post.removed", topic).Scan(&closed, &author); err != nil {
		return err
	}
	if closePoll {
		if actor != author && user.Role != "owner" {
			return errOwner
		}
		if _, err := tx.ExecContext(ctx, "UPDATE topic_polls SET closed=1 WHERE topic_id=?", topic); err != nil {
			return err
		}
	} else {
		if closed {
			return errPollClosed
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO poll_votes(topic_id,user_id,choice)
SELECT topic_id,?,position FROM poll_choices WHERE topic_id=? AND position=?
ON CONFLICT(topic_id,user_id) DO UPDATE SET choice=excluded.choice`, actor, topic, choice)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return sql.ErrNoRows
		}
	}
	return tx.Commit()
}

func (a *App) vote(w http.ResponseWriter, r *http.Request) {
	choices := r.PostForm["choice"]
	if len(choices) != 1 {
		a.fail(w, r, http.StatusBadRequest, "Choose one poll answer.")
		return
	}
	choice, err := strconv.Atoi(choices[0])
	if err != nil || choice < 1 || choice > 8 {
		a.fail(w, r, http.StatusBadRequest, "Choose one poll answer.")
		return
	}
	a.applyPollChange(w, r, choice, false)
}

func (a *App) closePoll(w http.ResponseWriter, r *http.Request) {
	a.applyPollChange(w, r, 0, true)
}

func (a *App) applyPollChange(w http.ResponseWriter, r *http.Request, choice int, closePoll bool) {
	id := pathID(r)
	if err := a.store.changePoll(r.Context(), id, state(r).User.ID, choice, closePoll); err != nil {
		if errors.Is(err, errPollClosed) {
			a.fail(w, r, http.StatusConflict, err.Error())
		} else {
			a.storeError(w, r, err)
		}
		return
	}
	a.redirect(w, r, navigation.Link(fmt.Sprintf("/topics/%d#poll", id), readingList(navigation.Return(r.URL.Query()))))
}
