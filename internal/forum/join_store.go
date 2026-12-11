// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/airencracken/comfylib/join"
)

// joinStore keeps requests to join on the users table for comfylib join. A
// pending account is a row whose join_nonce is set; it holds its username
// but can do nothing until an owner approves it. Every query that treats a
// row as a member leaves pending accounts out with join_nonce IS NULL.
type joinStore struct{ db *sql.DB }

var _ join.Store = joinStore{}

// JoinStore returns the users table as comfylib join sees it.
func (s *Store) JoinStore() join.Store { return joinStore{db: s.db} }

func unixOrZero(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.Unix(v.Int64, 0).UTC()
}

// Create makes a pending member account in one immediate transaction, so
// concurrent requests can neither pass the cap nor share a username.
func (j joinStore) Create(ctx context.Context, a join.NewAccount, limit int) (join.Request, error) {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return join.Request{}, err
	}
	defer rollback(tx)
	var taken bool
	// The username column compares without case, as registration does.
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE username = ?)", a.Username).Scan(&taken); err != nil {
		return join.Request{}, err
	}
	if taken {
		return join.Request{}, join.ErrTaken
	}
	var waiting int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE join_nonce IS NOT NULL AND join_requested_at > ?",
		a.Requested.Add(-join.Lifetime).Unix()).Scan(&waiting); err != nil {
		return join.Request{}, err
	}
	if waiting >= limit {
		return join.Request{}, join.ErrPaused
	}
	if a.PasswordHash == "" {
		// Witmoot makes accounts only from the request form; a request
		// without a password could never sign in.
		return join.Request{}, join.ErrConfig
	}
	at := a.Requested.UTC().Truncate(time.Second)
	result, err := tx.ExecContext(ctx, `INSERT INTO users(username, password_hash, role, created_at, join_nonce, join_requested_at, join_message, join_via)
		VALUES (?, ?, 'member', ?, ?, ?, ?, ?)`, a.Username, a.PasswordHash, at.Unix(), a.Nonce, at.Unix(), a.Message, a.Via)
	if err != nil {
		return join.Request{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return join.Request{}, err
	}
	if err := tx.Commit(); err != nil {
		return join.Request{}, err
	}
	return join.Request{ID: id, Username: a.Username, Message: a.Message, Via: a.Via, Requested: at, Nonce: a.Nonce, State: join.Pending}, nil
}

// Lookup returns a pending account, a member who joined by request with the
// record of it, or any other member with its name alone. Deleted accounts
// are gone. An approver whose account was deleted is reported as zero.
func (j joinStore) Lookup(ctx context.Context, id int64) (join.Request, error) {
	var r join.Request
	var nonce sql.NullString
	var requested, approved sql.NullInt64
	var approver int64
	err := j.db.QueryRowContext(ctx, `SELECT u.id, u.username, u.join_nonce, u.join_requested_at, u.join_message, u.join_via, u.join_approved_at,
		coalesce((SELECT a.id FROM users a WHERE a.id = u.join_approved_by AND a.deleted = 0), 0)
		FROM users u WHERE u.id = ? AND u.deleted = 0`, id).
		Scan(&r.ID, &r.Username, &nonce, &requested, &r.Message, &r.Via, &approved, &approver)
	if errors.Is(err, sql.ErrNoRows) {
		return join.Request{}, join.ErrNotFound
	}
	if err != nil {
		return join.Request{}, err
	}
	switch {
	case nonce.Valid:
		r.State, r.Nonce, r.Requested = join.Pending, nonce.String, unixOrZero(requested)
	case approved.Valid:
		r.State, r.Requested, r.Approved, r.Approver = join.Member, unixOrZero(requested), unixOrZero(approved), approver
	default:
		r = join.Request{ID: r.ID, Username: r.Username, State: join.Member}
	}
	return r, nil
}

// List returns live pending requests, oldest first.
func (j joinStore) List(ctx context.Context, since time.Time) ([]join.Request, error) {
	return collect(ctx, j.db, `SELECT id, username, join_nonce, join_requested_at, join_message, join_via FROM users
		WHERE join_nonce IS NOT NULL AND join_requested_at > ? ORDER BY join_requested_at, id`, []any{since.Unix()},
		func(rows *sql.Rows) (join.Request, error) {
			r := join.Request{State: join.Pending}
			var requested int64
			err := rows.Scan(&r.ID, &r.Username, &r.Nonce, &requested, &r.Message, &r.Via)
			r.Requested = time.Unix(requested, 0).UTC()
			return r, err
		})
}

// Count counts live pending requests, for the owners' badge.
func (j joinStore) Count(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := j.db.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE join_nonce IS NOT NULL AND join_requested_at > ?", since.Unix()).Scan(&n)
	return n, err
}

// Approve makes a live pending account an ordinary member in one statement.
// The role stays member; the account's join date becomes the approval.
func (j joinStore) Approve(ctx context.Context, key join.Key, approver int64, at, since time.Time) (bool, error) {
	result, err := j.db.ExecContext(ctx, `UPDATE users SET join_nonce = NULL, join_approved_by = ?3, join_approved_at = ?4, created_at = ?4
		WHERE id = ?1 AND join_nonce = ?2 AND join_requested_at > ?5`, key.ID, key.Nonce, approver, at.Unix(), since.Unix())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// Remove deletes a pending account with the key, freeing its username.
func (j joinStore) Remove(ctx context.Context, key join.Key) (bool, error) {
	result, err := j.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?1 AND join_nonce = ?2", key.ID, key.Nonce)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// Expire deletes every pending account requested at or before before.
func (j joinStore) Expire(ctx context.Context, before time.Time) (int, error) {
	result, err := j.db.ExecContext(ctx, "DELETE FROM users WHERE join_nonce IS NOT NULL AND join_requested_at <= ?", before.Unix())
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}
