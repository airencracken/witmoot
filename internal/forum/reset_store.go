package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"time"

	"github.com/airencracken/comfylib/join"
)

// TokenPurpose distinguishes the flows that use one-time tokens, so a token
// minted for one can never be redeemed for another. Password resets are the
// only flow today; email verification would be the next.
type TokenPurpose string

const (
	// TokenPasswordReset authorises choosing a new password.
	TokenPasswordReset TokenPurpose = "password_reset"
)

// errAuthToken covers every way a one-time token can be unusable: unknown,
// expired, already spent, or minted for a different purpose. Callers cannot
// tell them apart, which is deliberate.
var errAuthToken = errors.New("that reset link is invalid or has expired")

// CreateAuthToken records a single-use token. The caller passes the digest,
// never the token itself. Any earlier token for the same person and purpose is
// removed first, so only the newest link works.
func (s *Store) CreateAuthToken(ctx context.Context, userID int64, purpose TokenPurpose, tokenHash string, expiresAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := requireActive(ctx, tx, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM auth_tokens WHERE user_id = ? AND purpose = ?", userID, string(purpose)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO auth_tokens(token_hash, user_id, purpose, created_at, expires_at) VALUES (?, ?, ?, ?, ?)", tokenHash, userID, string(purpose), time.Now().Unix(), expiresAt.Unix()); err != nil {
		return fmt.Errorf("insert auth token: %w", err)
	}
	return tx.Commit()
}

// consumeAuthToken redeems a token and returns the account it belonged to.
// Marking it used and reading the owner happen in the caller's transaction, so
// a token cannot be redeemed twice even if two requests arrive together.
func consumeAuthToken(ctx context.Context, tx *sql.Tx, tokenHash string, purpose TokenPurpose, at time.Time) (User, error) {
	var userID int64
	var usedAt sql.NullInt64
	var expiresAt int64
	err := tx.QueryRowContext(ctx, "SELECT user_id, used_at, expires_at FROM auth_tokens WHERE token_hash = ? AND purpose = ?", tokenHash, string(purpose)).Scan(&userID, &usedAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, errAuthToken
	}
	if err != nil {
		return User{}, err
	}
	if usedAt.Valid || expiresAt <= at.Unix() {
		return User{}, errAuthToken
	}
	if err := requireActive(ctx, tx, userID); errors.Is(err, errSuspended) || errors.Is(err, sql.ErrNoRows) {
		return User{}, errAuthToken
	} else if err != nil {
		return User{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE auth_tokens SET used_at = ? WHERE token_hash = ? AND used_at IS NULL", at.Unix(), tokenHash)
	if err != nil {
		return User{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return User{}, err
	}
	if affected != 1 {
		return User{}, errAuthToken // lost a race to another request
	}
	var u User
	if err := tx.QueryRowContext(ctx, "SELECT id, username, role, created_at, can_invite, coalesce(invited_by, 0), invited_by_name, coalesce(invitation_id, 0), email, timezone FROM users WHERE id = ?", userID).Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.CanInvite, &u.InvitedBy, &u.InvitedByName, &u.InvitationID, &u.Email, &u.Timezone); err != nil {
		return User{}, err
	}
	return u, nil
}

// AuthTokenValid reports whether a token could still be redeemed, without
// spending it. The reset form is reached by a GET and a person may load it
// twice, so validity has to be checkable without consuming the token.
func (s *Store) AuthTokenValid(ctx context.Context, tokenHash string, purpose TokenPurpose, at time.Time) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username, u.role, u.created_at, u.can_invite, coalesce(u.invited_by, 0), u.invited_by_name, coalesce(u.invitation_id, 0), u.email, u.timezone
		FROM auth_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND t.purpose = ? AND t.used_at IS NULL AND t.expires_at > ? AND u.suspended = 0 AND u.join_nonce IS NULL`, tokenHash, string(purpose), at.Unix()).Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.CanInvite, &u.InvitedBy, &u.InvitedByName, &u.InvitationID, &u.Email, &u.Timezone)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, errAuthToken
	}
	return u, err
}

// DeleteAuthTokensForUser clears an account's outstanding tokens of one kind,
// so a link an owner no longer wants to honour stops working.
func (s *Store) DeleteAuthTokensForUser(ctx context.Context, userID int64, purpose TokenPurpose) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM auth_tokens WHERE user_id = ? AND purpose = ?", userID, string(purpose))
	return err
}

// SetPassword is an operator's password reset, from the command line or the
// admin terminal. It replaces the password and revokes the account's
// sessions, reset links and API keys together; a failure changes none.
func (s *Store) SetPassword(ctx context.Context, userID int64, passwordHash string) error {
	return s.replacePassword(ctx, userID, passwordHash, true)
}

// ChangePassword is a member changing their own password. Sessions and reset
// links end as with a reset, but API keys keep working: the member knew the
// old password and the account page says how many keys remain.
func (s *Store) ChangePassword(ctx context.Context, userID int64, passwordHash string) error {
	return s.replacePassword(ctx, userID, passwordHash, false)
}

func (s *Store) replacePassword(ctx context.Context, userID int64, passwordHash string, revokeKeys bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := setPassword(ctx, tx, userID, passwordHash, revokeKeys); err != nil {
		return err
	}
	return tx.Commit()
}

// ResetPassword consumes a reset link and updates credentials atomically. The
// caller must validate and hash the password before starting this operation.
func (s *Store) ResetPassword(ctx context.Context, tokenHash, passwordHash string, at time.Time) (User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer rollback(tx)
	u, err := consumeAuthToken(ctx, tx, tokenHash, TokenPasswordReset, at)
	if err != nil {
		return User{}, err
	}
	if err := setPassword(ctx, tx, u.ID, passwordHash, true); err != nil {
		return User{}, err
	}
	return u, tx.Commit()
}

// setPassword replaces the password and ends sessions and reset links. With
// revokeKeys, as for any reset, it also revokes API keys in the same
// transaction, so nobody keeps reading through a key after losing the
// account's password.
func setPassword(ctx context.Context, tx *sql.Tx, userID int64, passwordHash string, revokeKeys bool) error {
	result, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = ?", passwordHash, userID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		return err
	}
	if revokeKeys {
		if _, err := tx.ExecContext(ctx, "DELETE FROM api_keys WHERE user_id = ?", userID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM auth_tokens WHERE user_id = ? AND purpose = ?", userID, string(TokenPasswordReset))
	return err
}

// SetEmail records an optional address for one account.
func (s *Store) SetEmail(ctx context.Context, userID int64, email string) error {
	result, err := s.db.ExecContext(ctx, "UPDATE users SET email = ? WHERE id = ?", email, userID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MemberReset reports one account and whether a reset link is waiting for it.
type MemberReset struct {
	User
	Pending   bool
	HasAvatar bool
	// JoinRecord says how the member joined, when they asked to join and an
	// owner approved them.
	JoinRecord template.HTML

	joinRequested, joinApproved sql.NullInt64
	joinMessage, joinVia        string
	joinApprover                int64
	joinApproverName            string
}

// joinRequest is the member's record as comfylib join reads it.
func (m MemberReset) joinRequest() join.Request {
	r := join.Request{ID: m.ID, Username: m.Username, State: join.Member}
	if m.joinApproved.Valid {
		r.Message, r.Via, r.Requested = m.joinMessage, m.joinVia, unixOrZero(m.joinRequested)
		r.Approved, r.Approver = unixOrZero(m.joinApproved), m.joinApprover
	}
	return r
}

// Members lists every account for the owner's member page.
func (s *Store) Members(ctx context.Context) ([]MemberReset, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.username, u.role, u.created_at, u.can_invite, coalesce(u.invited_by, 0), u.invited_by_name, coalesce(u.invitation_id, 0), u.email,
		EXISTS(SELECT 1 FROM auth_tokens t WHERE t.user_id = u.id AND t.purpose = 'password_reset' AND t.used_at IS NULL AND t.expires_at > ?) AS pending,
		EXISTS(SELECT 1 FROM user_avatars va WHERE va.user_id = u.id) AS has_avatar, u.suspended, u.suspension_revision,
		u.join_requested_at, u.join_approved_at, u.join_message, u.join_via, coalesce(approver.id, 0), coalesce(approver.username, '')
		FROM users u LEFT JOIN users approver ON approver.id = u.join_approved_by AND approver.deleted = 0 WHERE u.deleted=0 AND u.join_nonce IS NULL ORDER BY u.role DESC, u.username COLLATE NOCASE`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var members []MemberReset
	for rows.Next() {
		var m MemberReset
		if err := rows.Scan(&m.ID, &m.Username, &m.Role, &m.CreatedAt, &m.CanInvite, &m.InvitedBy, &m.InvitedByName, &m.InvitationID, &m.Email, &m.Pending, &m.HasAvatar, &m.Suspended, &m.SuspensionRevision,
			&m.joinRequested, &m.joinApproved, &m.joinMessage, &m.joinVia, &m.joinApprover, &m.joinApproverName); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}
