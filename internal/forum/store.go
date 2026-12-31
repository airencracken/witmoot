package forum

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"github.com/airencracken/comfylib/analytics"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"witmoot/internal/instance"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	db    *sql.DB
	guard io.Closer
}

type User struct {
	ID                 int64
	Username           string
	Role               string
	CreatedAt          int64
	CanInvite          bool
	InvitedBy          int64
	InvitedByName      string
	InvitationID       int64
	Email              string
	Timezone           string
	Suspended          bool
	SuspensionRevision int64
	// AwaitingApproval marks a pending account, which asked to join and
	// can do nothing until an owner approves it. Only Credentials reports
	// one, so sign-in can show the waiting page.
	AwaitingApproval bool
}

type Board struct {
	ID                          int64
	Category, Name, Description string
	Topics, Posts               int
	LastTitle, LastAuthor       string
	LastTopicID, LastAt         int64
	Restricted                  bool
	Archived                    bool
	Access                      string
	Revision                    int64
}

type Topic struct {
	ID, BoardID              int64
	Title, Author, BoardName string
	CreatedAt, UpdatedAt     int64
	Replies                  int
	Audience                 Audience
	BoardRestricted          bool
	BoardArchived            bool
	BoardAccess              string
}

type Post struct {
	Topic                                 Topic
	References                            []Reference
	ID                                    int64
	Body, Author                          string
	CreatedAt, JoinedAt                   int64
	Number                                int
	Images                                []Attachment
	TopicID, AuthorID, EditedAt, Revision int64
	CanEdit                               bool
	HasAvatar                             bool
	Removed                               bool
}

type Stats struct{ Topics, Posts, Members int }

// OpenStore creates or upgrades a database. It makes no backup first, so it is
// for new, disposable and test instances. OpenInstance is for the others.
func OpenStore(path string) (*Store, error) {
	return openStore(path, func(s *Store, _ string) error { return s.migrate() })
}

// OpenCurrentStore refuses schema changes in account and inspection commands.
func OpenCurrentStore(path string) (*Store, error) {
	guard, err := instance.Acquire(path, false)
	if err != nil {
		return nil, err
	}
	store, err := openStore(path, nil)
	if err != nil {
		return nil, errors.Join(err, guard.Close())
	}
	store.guard = guard
	return store, nil
}

// openStore opens the database at path. Without upgrade it refuses one that
// needs any change.
func openStore(path string, upgrade func(s *Store, path string) error) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := u.Query()
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	// Take the write lock when a transaction begins. A deferred transaction
	// that reads first and then writes cannot wait for a busy database: SQLite
	// fails it at the write instead of honoring busy_timeout.
	q.Add("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if upgrade == nil {
		var version int
		err := db.QueryRow("PRAGMA user_version").Scan(&version)
		if err != nil {
			return nil, errors.Join(err, db.Close())
		}
		if version != len(migrationFiles) {
			return nil, errors.Join(fmt.Errorf("database schema %d does not match this binary (%d); stop Witmoot and run witmoot migrate explicitly", version, len(migrationFiles)), db.Close())
		}
		return s, nil
	}
	if err := upgrade(s, abs); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := analytics.Initialize(context.Background(), db, time.Now()); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.guard != nil {
		return errors.Join(s.db.Close(), s.guard.Close())
	}
	return s.db.Close()
}

// closeRows releases a result set once it has been read. Callers check
// rows.Err for the outcome, so a failure here is only logged.
func closeRows(rows *sql.Rows) { closeLogged("query results", rows) }

// closeLogged closes c where a failure can no longer change the result, such
// as an upload already read in full, and logs it instead.
func closeLogged(what string, c io.Closer) {
	if err := c.Close(); err != nil {
		slog.Error("close "+what, "error", err)
	}
}

// rollback ends a transaction that was not committed. After Commit it does
// nothing; any other failure is logged because the caller's result is already
// decided by then.
func rollback(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		slog.Error("roll back transaction", "error", err)
	}
}

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer rollback(tx)
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	files := migrationFiles

	if version > len(files) {
		return fmt.Errorf("database schema %d is newer than this application supports", version)
	}
	for version < len(files) {
		migration, err := migrations.ReadFile("migrations/" + files[version])
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(migration)); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		version++
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// boardsQuery takes the reader. Each board's counts and latest conversation
// come from one grouped pass over the readable conversations, rather than a
// subquery per board. SQLite takes the bare id, title and updated_at columns
// from the row holding the maximum, which orders by activity and then id.
const boardsQuery = visibleTopics + `, board_totals AS MATERIALIZED (
 SELECT board_id,count(*) AS topics,sum(post_count) AS posts,
 max(format('%020d %020d',updated_at,id)) AS latest,id,title,updated_at
 FROM visible_topics GROUP BY board_id
)
SELECT b.id, b.category, b.name, b.description, b.restricted, b.access, b.archived,
 coalesce(t.topics,0), coalesce(t.posts,0),
 coalesce(t.id, 0), coalesce(t.title, ''), coalesce(t.updated_at, 0),
 coalesce((SELECT CASE WHEN u.deleted THEN 'Former member' ELSE u.username END FROM posts p JOIN users u ON u.id = p.author_id WHERE p.topic_id = t.id ORDER BY p.id DESC LIMIT 1), '')
 FROM visible_boards b LEFT JOIN board_totals t ON t.board_id=b.id
 ORDER BY b.position`

func (s *Store) Boards(ctx context.Context, reader *User) ([]Board, error) {
	rows, err := s.db.QueryContext(ctx, boardsQuery, readerArgs(reader)...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var boards []Board
	for rows.Next() {
		var b Board
		if err := rows.Scan(&b.ID, &b.Category, &b.Name, &b.Description, &b.Restricted, &b.Access, &b.Archived, &b.Topics, &b.Posts, &b.LastTopicID, &b.LastTitle, &b.LastAt, &b.LastAuthor); err != nil {
			return nil, err
		}
		boards = append(boards, b)
	}
	return boards, rows.Err()
}

func (s *Store) Board(ctx context.Context, id int64, reader *User) (Board, error) {
	return readBoard(ctx, s.db, id, reader)
}

func readBoard(ctx context.Context, q rowQuerier, id int64, reader *User) (Board, error) {
	var b Board
	err := q.QueryRowContext(ctx, visibleTopics+"SELECT id, category, name, description, restricted, access, revision, archived FROM visible_boards WHERE id = ?", append(readerArgs(reader), id)...).Scan(&b.ID, &b.Category, &b.Name, &b.Description, &b.Restricted, &b.Access, &b.Revision, &b.Archived)
	return b, err
}

// statsQuery takes the reader.
const statsQuery = visibleTopics + `SELECT count(*), coalesce(sum(post_count),0), (SELECT count(*) FROM users WHERE deleted=0 AND join_nonce IS NULL) FROM visible_topics`

// memberCount counts the accounts that have not been deleted, leaving out
// requests to join that no owner has approved.
func (s *Store) memberCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE deleted=0 AND join_nonce IS NULL").Scan(&n)
	return n, err
}

func (s *Store) Stats(ctx context.Context, reader *User) (Stats, error) {
	var v Stats
	err := s.db.QueryRowContext(ctx, statsQuery, readerArgs(reader)...).Scan(&v.Topics, &v.Posts, &v.Members)
	return v, err
}

const topicSelect = visibleTopics + `SELECT t.id, t.board_id, t.title, CASE WHEN u.deleted THEN 'Former member' ELSE u.username END, b.name, t.created_at, t.updated_at,
	t.post_count - 1, t.audience, b.restricted, b.access, b.archived FROM visible_topics t JOIN users u ON u.id = t.author_id JOIN visible_boards b ON b.id = t.board_id `

// topicsQuery builds the conversation list for a board, the active boards or
// a search, with its arguments.
func topicsQuery(boardID int64, query string, limit, offset int, reader *User) (string, []any) {
	where := "WHERE 1=1"
	args := readerArgs(reader)
	if boardID != 0 {
		where += " AND t.board_id = ?"
		args = append(args, boardID)
	} else if query == "" {
		where += " AND b.archived = 0"
	}
	if query != "" {
		pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(query) + "%"
		where += ` AND (t.title LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM posts p WHERE p.topic_id = t.id AND p.removed = 0 AND p.body LIKE ? ESCAPE '\'))`
		args = append(args, pattern, pattern)
	}
	return topicSelect + where + " ORDER BY t.updated_at DESC, t.id DESC LIMIT ? OFFSET ?", append(args, limit+1, offset)
}

func (s *Store) Topics(ctx context.Context, boardID int64, query string, limit, offset int, reader *User) ([]Topic, bool, error) {
	statement, args := topicsQuery(boardID, query, limit, offset, reader)
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var topics []Topic
	for rows.Next() {
		var t Topic
		if err := rows.Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.BoardName, &t.CreatedAt, &t.UpdatedAt, &t.Replies, &t.Audience, &t.BoardRestricted, &t.BoardAccess, &t.BoardArchived); err != nil {
			return nil, false, err
		}
		topics = append(topics, t)
	}
	more := len(topics) > limit
	if more {
		topics = topics[:limit]
	}
	return topics, more, rows.Err()
}

func (s *Store) Topic(ctx context.Context, id int64, reader *User) (Topic, error) {
	return readTopic(ctx, s.db, id, reader)
}

// latestPostQuery takes the reader, then the conversation.
const latestPostQuery = visibleTopics + `SELECT p.id,
		(SELECT count(*) FROM posts earlier WHERE earlier.topic_id=p.topic_id AND earlier.id<=p.id)
		FROM posts p JOIN visible_topics t ON t.id=p.topic_id
		WHERE p.topic_id=? AND p.removed=0 ORDER BY p.id DESC LIMIT 1`

func (s *Store) latestTopicPost(ctx context.Context, topicID int64, reader *User) (Post, error) {
	post := Post{TopicID: topicID}
	err := s.db.QueryRowContext(ctx, latestPostQuery,
		append(readerArgs(reader), topicID)...).Scan(&post.ID, &post.Number)
	return post, err
}

func readTopic(ctx context.Context, db rowQuerier, id int64, reader *User) (Topic, error) {
	var t Topic
	err := db.QueryRowContext(ctx, topicSelect+" WHERE t.id = ?", append(readerArgs(reader), id)...).Scan(&t.ID, &t.BoardID, &t.Title, &t.Author, &t.BoardName, &t.CreatedAt, &t.UpdatedAt, &t.Replies, &t.Audience, &t.BoardRestricted, &t.BoardAccess, &t.BoardArchived)
	return t, err
}

// postsQuery takes the reader, the conversation twice, the offset, then the
// page limit. The offset is walked in the conversation's index alone, so a
// late page does not read every earlier post.
const postsQuery = visibleTopics + `SELECT p.id, p.body, CASE WHEN u.deleted THEN 'Former member' ELSE u.username END, p.created_at, u.created_at, p.author_id, p.topic_id, p.edited_at, p.revision, (SELECT EXISTS(SELECT 1 FROM user_avatars va WHERE va.user_id = p.author_id)), p.removed FROM posts p JOIN users u ON u.id = p.author_id JOIN visible_topics t ON t.id = p.topic_id WHERE p.topic_id = ?
 AND p.id >= coalesce((SELECT id FROM posts page WHERE page.topic_id = ? ORDER BY page.id LIMIT 1 OFFSET ?), 9223372036854775807)
 ORDER BY p.id LIMIT ?`

func (s *Store) Posts(ctx context.Context, topicID int64, limit, offset int, reader *User) ([]Post, bool, error) {
	rows, err := s.db.QueryContext(ctx, postsQuery, append(readerArgs(reader), topicID, topicID, offset, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer closeRows(rows)
	var posts []Post
	for rows.Next() {
		var p Post
		if err := rows.Scan(&p.ID, &p.Body, &p.Author, &p.CreatedAt, &p.JoinedAt, &p.AuthorID, &p.TopicID, &p.EditedAt, &p.Revision, &p.HasAvatar, &p.Removed); err != nil {
			return nil, false, err
		}
		p.Number = offset + len(posts) + 1
		posts = append(posts, p)
	}
	more := len(posts) > limit
	if more {
		posts = posts[:limit]
	}
	return posts, more, rows.Err()
}

func (s *Store) CreateTopic(ctx context.Context, boardID, authorID int64, title, body string, audience Audience, images ...Attachment) (int64, error) {
	return s.createTopic(ctx, boardID, authorID, title, body, audience, topicExtras{}, images)
}

// topicExtras are the optional poll and event chosen when a conversation starts.
type topicExtras struct {
	Poll  *pollSpec
	Event *eventSpec
}

func (s *Store) createTopic(ctx context.Context, boardID, authorID int64, title, body string, audience Audience, extras topicExtras, images []Attachment) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer rollback(tx)
	board, mode, err := boardForWriter(ctx, tx, boardID, authorID)
	if err != nil {
		return 0, err
	}
	if audience != board.Audience(mode) {
		return 0, errAudienceChanged
	}
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, "INSERT INTO topics(id, board_id, author_id, title, created_at, updated_at, audience) VALUES ((SELECT last_id + 1 FROM object_sequences WHERE kind = 'topics'), ?, ?, ?, ?, ?, ?)", boardID, authorID, title, now, now, audience)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	post, err := tx.ExecContext(ctx, "INSERT INTO posts(id, topic_id, author_id, body, created_at) VALUES ((SELECT last_id + 1 FROM object_sequences WHERE kind = 'posts'), ?, ?, ?, ?)", id, authorID, body, now)
	if err != nil {
		return 0, err
	}
	postID, err := post.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := attachImages(ctx, tx, postID, images); err != nil {
		return 0, err
	}
	if err := recordMentions(ctx, tx, postID, id, authorID, body, ""); err != nil {
		return 0, err
	}
	if err := deleteDraft(ctx, tx, authorID, draftTarget{board: boardID}); err != nil {
		return 0, err
	}
	if err := addTopicPoll(ctx, tx, id, postID, extras.Poll); err != nil {
		return 0, err
	}
	if err := addTopicEvent(ctx, tx, id, postID, extras.Event); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Store) Reply(ctx context.Context, topicID, authorID int64, body string, images ...Attachment) (int64, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer rollback(tx)
	if _, err := canWrite(ctx, tx, authorID); err != nil {
		return 0, 0, err
	}
	var accessible bool
	if err := tx.QueryRowContext(ctx, `SELECT t.audience != 'owners' OR u.role = 'owner' FROM topics t JOIN users u ON u.id = ? WHERE t.id = ?`, authorID, topicID).Scan(&accessible); err != nil {
		return 0, 0, err
	}
	if !accessible {
		return 0, 0, sql.ErrNoRows
	}
	var boardID int64
	if err := tx.QueryRowContext(ctx, "SELECT board_id FROM topics WHERE id = ?", topicID).Scan(&boardID); err != nil {
		return 0, 0, err
	}
	if _, _, err := boardForWriter(ctx, tx, boardID, authorID); err != nil {
		return 0, 0, err
	}
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, "INSERT INTO posts(id, topic_id, author_id, body, created_at) VALUES ((SELECT last_id + 1 FROM object_sequences WHERE kind = 'posts'), ?, ?, ?, ?)", topicID, authorID, body, now)
	if err != nil {
		return 0, 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, 0, err
	}
	if err := attachImages(ctx, tx, id, images); err != nil {
		return 0, 0, err
	}
	if err := recordMentions(ctx, tx, id, topicID, authorID, body, ""); err != nil {
		return 0, 0, err
	}
	if err := deleteDraft(ctx, tx, authorID, draftTarget{topic: topicID}); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE topics SET updated_at = ? WHERE id = ?", now, topicID); err != nil {
		return 0, 0, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM posts WHERE topic_id = ?", topicID).Scan(&count); err != nil {
		return 0, 0, err
	}
	return id, count, tx.Commit()
}

var errUsernameTaken = errors.New("that username is already in use")

func (s *Store) CreateUser(ctx context.Context, name, hash string) (int64, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO users(username, password_hash, created_at) VALUES (?, ?, ?) ON CONFLICT(username) DO NOTHING`, name, hash, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, errUsernameTaken
	}
	return result.LastInsertId()
}

func (s *Store) Credentials(ctx context.Context, name string) (User, string, error) {
	var u User
	var hash string
	err := s.db.QueryRowContext(ctx, "SELECT id, username, role, created_at, can_invite, coalesce(invited_by, 0), invited_by_name, coalesce(invitation_id, 0), email, timezone, suspended, suspension_revision, join_nonce IS NOT NULL, password_hash FROM users WHERE username = ? AND deleted=0", name).Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.CanInvite, &u.InvitedBy, &u.InvitedByName, &u.InvitationID, &u.Email, &u.Timezone, &u.Suspended, &u.SuspensionRevision, &u.AwaitingApproval, &hash)
	return u, hash, err
}

// UserByID returns one member account without its credential material. A
// pending request to join is not an account yet.
func (s *Store) UserByID(ctx context.Context, id int64) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, "SELECT id, username, role, created_at, can_invite, coalesce(invited_by, 0), invited_by_name, coalesce(invitation_id, 0), email, timezone, suspended, suspension_revision FROM users WHERE id = ? AND deleted=0 AND join_nonce IS NULL", id).Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.CanInvite, &u.InvitedBy, &u.InvitedByName, &u.InvitationID, &u.Email, &u.Timezone, &u.Suspended, &u.SuspensionRevision)
	return u, err
}

func (s *Store) Session(ctx context.Context, hash string) (*User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username, u.role, u.created_at, u.can_invite, coalesce(u.invited_by, 0), u.invited_by_name, coalesce(u.invitation_id, 0), u.email, u.timezone FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ? AND s.expires_at > ? AND u.suspended = 0 AND u.join_nonce IS NULL`, hash, time.Now().Unix()).Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.CanInvite, &u.InvitedBy, &u.InvitedByName, &u.InvitationID, &u.Email, &u.Timezone)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

// NewSession stores a session for an active account. Sign-ins are not recorded
// per member: activity metrics keep only counts a server log would show.
func (s *Store) NewSession(ctx context.Context, hash string, userID int64, expires time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := requireActive(ctx, tx, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= ?", time.Now().Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO sessions(token_hash, user_id, expires_at) VALUES (?, ?, ?)", hash, userID, expires.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", hash)
	return err
}

var errInvitation = errors.New("this invitation is invalid, expired, revoked, or has no uses left")

// errApproval refuses an account without an invitation on an Open site that
// approves new accounts; the person asks to join instead.
var errApproval = userError("New accounts here wait for an owner's approval. Ask to join instead, or use an invitation.")

func (s *Store) Register(ctx context.Context, name, passwordHash, inviteHash string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer rollback(tx)
	access, err := readAccess(ctx, tx)
	if err != nil {
		return 0, err
	}
	mode := access.Mode
	if mode == ModePersonal {
		return 0, errPersonal
	}
	// Read with the insert, so turning approval on stops registrations
	// without an invitation from that moment.
	if inviteHash == "" && access.Approval() {
		return 0, errApproval
	}
	var inviterID, invitationID any
	var inviterName string
	if inviteHash != "" || mode != ModeOpen {
		var invite struct {
			ID        int64
			CreatedBy int64
			Creator   string
		}
		if err := tx.QueryRowContext(ctx, `SELECT i.id, i.created_by, u.username FROM invitations i JOIN users u ON u.id = i.created_by WHERE i.token_hash = ?
			AND u.suspended = 0 AND u.deleted = 0 AND u.join_nonce IS NULL AND (u.role = 'owner' OR u.can_invite = 1)`, inviteHash).Scan(&invite.ID, &invite.CreatedBy, &invite.Creator); err != nil {
			return 0, errInvitation
		}
		result, err := tx.ExecContext(ctx, `UPDATE invitations SET uses = uses + 1 WHERE token_hash = ? AND revoked_at IS NULL
			AND (expires_at IS NULL OR expires_at > ?) AND (max_uses = 0 OR uses < max_uses)`, inviteHash, time.Now().Unix())
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, errInvitation
		}
		inviterID, invitationID, inviterName = invite.CreatedBy, invite.ID, invite.Creator
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO users(username, password_hash, created_at, invited_by, invited_by_name, invitation_id) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(username) DO NOTHING`, name, passwordHash, time.Now().Unix(), inviterID, inviterName, invitationID)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, errUsernameTaken
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Store) CreateOwner(ctx context.Context, name, passwordHash string) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO users(username, password_hash, role, created_at) VALUES (?, ?, 'owner', ?) ON CONFLICT(username) DO NOTHING`, name, passwordHash, time.Now().Unix())
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errUsernameTaken
	}
	return nil
}
