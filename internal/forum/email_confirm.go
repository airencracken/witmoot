// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/airencracken/comfylib/smtp"
	"github.com/airencracken/comfylib/token"
)

const (
	// emailConfirmTTL is how long a confirmation link works.
	emailConfirmTTL = 24 * time.Hour
	// emailConfirmGap is the least time between two confirmation mails.
	emailConfirmGap = 10 * time.Minute
	// emailConfirmDaily caps confirmation mails per member per day, whatever
	// addresses they were sent to.
	emailConfirmDaily = 5
	// emailConfirmPerAddress caps confirmation mails to one address per day
	// across all members, so several accounts cannot flood one inbox.
	emailConfirmPerAddress = 3
	// emailChangeGap is the least time between two address changes from the
	// account page.
	emailChangeGap = 10 * time.Minute
	// emailConfirmKeep is how long confirmation rows are kept; it must be
	// longer than the 24-hour window the limits count.
	emailConfirmKeep = 72 * time.Hour
)

var (
	errConfirmTooSoon = userError("A confirmation link was sent a moment ago. Check your inbox, or ask again in a few minutes.")
	errConfirmLink    = userError("This confirmation link is invalid, has been used, or has expired. Ask for a new one from your account.")
	errNoEmail        = userError("Add an email address before turning on the weekly digest.")
	errEmailTooSoon   = userError("You changed your email address a moment ago. Try again in a few minutes.")
)

// emailState is where a member's address stands with confirmation.
type emailState struct {
	Email     string
	Confirmed bool
	// Pending is true while an unused, unexpired link for this address waits.
	Pending bool
}

func (s *Store) emailState(ctx context.Context, userID int64, now time.Time) (emailState, error) {
	var e emailState
	err := s.db.QueryRowContext(ctx, `SELECT email, email<>'' AND confirmed_email=email,
 EXISTS (SELECT 1 FROM email_confirmations c WHERE c.user_id=u.id AND c.email=u.email AND c.used_at IS NULL AND c.expires_at>?)
 FROM users u WHERE id=? AND deleted=0`, now.Unix(), userID).Scan(&e.Email, &e.Confirmed, &e.Pending)
	return e, err
}

// issueEmailConfirmation records a new link for the member's current
// address and returns the token to mail. It refuses when the address is
// already confirmed (returning ""), and paces repeat requests.
func (s *Store) issueEmailConfirmation(ctx context.Context, userID int64, now time.Time) (code, email string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer rollback(tx)
	if err := requireActive(ctx, tx, userID); err != nil {
		return "", "", err
	}
	var confirmed bool
	if err := tx.QueryRowContext(ctx, "SELECT email, email<>'' AND confirmed_email=email FROM users WHERE id=?", userID).Scan(&email, &confirmed); err != nil {
		return "", "", err
	}
	if email == "" {
		return "", "", errNoEmail
	}
	if confirmed {
		return "", email, nil
	}
	// Every send counts, live or dead, whichever address it went to.
	day := now.Add(-24 * time.Hour).Unix()
	var recent, today, toAddress int
	if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM email_confirmations WHERE user_id=?1 AND created_at>?2),
 (SELECT count(*) FROM email_confirmations WHERE user_id=?1 AND created_at>?3),
 (SELECT count(*) FROM email_confirmations WHERE email=?4 AND created_at>?3)`,
		userID, now.Add(-emailConfirmGap).Unix(), day, email).Scan(&recent, &today, &toAddress); err != nil {
		return "", "", err
	}
	if recent > 0 || today >= emailConfirmDaily || toAddress >= emailConfirmPerAddress {
		return "", "", errConfirmTooSoon
	}
	code, hash := token.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,?,?,?)",
		hash, userID, email, now.Unix(), now.Add(emailConfirmTTL).Unix()); err != nil {
		return "", "", err
	}
	return code, email, tx.Commit()
}

// confirmEmail spends a link and confirms its address, but only while the
// address is still the member's current one.
func (s *Store) confirmEmail(ctx context.Context, code string, now time.Time) error {
	if !validToken(code) {
		return errConfirmLink
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var userID int64
	var email string
	err = tx.QueryRowContext(ctx, `SELECT c.user_id,c.email FROM email_confirmations c JOIN users u ON u.id=c.user_id
 WHERE c.token_hash=? AND c.used_at IS NULL AND c.expires_at>? AND c.email=u.email AND u.suspended=0 AND u.deleted=0`,
		token.Hash(code), now.Unix()).Scan(&userID, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return errConfirmLink
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE email_confirmations SET used_at=? WHERE token_hash=? AND used_at IS NULL", now.Unix(), token.Hash(code))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errConfirmLink
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET confirmed_email=email WHERE id=? AND email=?", userID, email); err != nil {
		return err
	}
	return tx.Commit()
}

// validConfirmation reports whether a link could still be spent, for the
// page that asks before confirming.
func (s *Store) validConfirmation(ctx context.Context, code string, now time.Time) (bool, error) {
	if !validToken(code) {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM email_confirmations c JOIN users u ON u.id=c.user_id
 WHERE c.token_hash=? AND c.used_at IS NULL AND c.expires_at>? AND c.email=u.email AND u.suspended=0 AND u.deleted=0)`,
		token.Hash(code), now.Unix()).Scan(&ok)
	return ok, err
}

// confirmationMessage asks the address's owner to confirm. It says nothing
// about the forum's content or the account, since it goes to an address
// nobody has vouched for yet.
func confirmationMessage(to, site, link string) smtp.Message {
	return smtp.Message{To: to, Subject: "Confirm your email for " + site, Body: fmt.Sprintf(`Hello,

Someone asked for weekly digests from %s to be sent to this address.
To confirm that this is your address, open this link:

%s

The link works once and expires in %s.

If you did not ask for this, ignore this email. Nothing more will be sent.
`, site, link, HumanDuration(emailConfirmTTL))}
}

// sendEmailConfirmation mails a link for the member's current address when
// it still needs one. It reports "" when nothing needed sending.
func (a *App) sendEmailConfirmation(r *http.Request, userID int64) (string, error) {
	code, email, err := a.store.issueEmailConfirmation(r.Context(), userID, a.clock())
	if err != nil || code == "" {
		return "", err
	}
	if err := a.mailer.Send(r.Context(), confirmationMessage(email, a.siteName(r), a.config.BaseURL+"/digest/confirm/"+code)); err != nil {
		slog.Error("send email confirmation", "user", userID, "error", err)
		// A mail that never left should not count against the member's
		// allowance, and its link must not work.
		if _, dropErr := a.store.db.ExecContext(r.Context(), "DELETE FROM email_confirmations WHERE token_hash=?", token.Hash(code)); dropErr != nil {
			return "", errors.Join(err, dropErr)
		}
		return "", errors.New("the confirmation email could not be sent")
	}
	return email, nil
}

// resendEmailConfirmation is the account page's "Send again".
func (a *App) resendEmailConfirmation(w http.ResponseWriter, r *http.Request) {
	user := state(r).User
	if !a.digestAvailable() {
		a.fail(w, r, http.StatusConflict, "Weekly digests are not available on this forum.")
		return
	}
	email, err := a.sendEmailConfirmation(r, user.ID)
	switch {
	case errors.Is(err, errConfirmTooSoon) || errors.Is(err, errNoEmail):
		a.render(w, r, http.StatusTooManyRequests, a.accountPage(r, err.Error(), "", user.Email))
	case err != nil:
		a.render(w, r, http.StatusBadGateway, a.accountPage(r, "The confirmation email could not be sent. Try again later.", "", user.Email))
	case email == "":
		a.redirect(w, r, "/account#account-digest")
	default:
		a.redirect(w, r, "/account?saved=confirm-sent#account-digest")
	}
}

// showEmailConfirmation asks before spending the link, since mail scanners
// open links on their own.
func (a *App) showEmailConfirmation(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("token")
	ok, err := a.store.validConfirmation(r.Context(), code, a.clock())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !ok {
		a.fail(w, r, http.StatusNotFound, errConfirmLink.Error())
		return
	}
	a.render(w, r, http.StatusOK, Page{View: "confirm-email", Title: "Confirm your email", ResetToken: code})
}

func (a *App) confirmEmailHandler(w http.ResponseWriter, r *http.Request) {
	err := a.store.confirmEmail(r.Context(), r.PathValue("token"), a.clock())
	if errors.Is(err, errConfirmLink) {
		a.fail(w, r, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, Page{View: "confirm-email", Title: "Email confirmed", Notice: "confirmed"})
}

// changeEmail is the account page's address change: paced, and recorded so
// the next change can be paced too. The trigger on users drops the old
// confirmation and kills waiting links in the same statement.
func (s *Store) changeEmail(ctx context.Context, userID int64, email string, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE users SET email=?1, email_changed_at=CASE WHEN email=?1 THEN email_changed_at ELSE ?2 END
 WHERE id=?3 AND (email=?1 OR email_changed_at<=?4)`, email, now.Unix(), userID, now.Add(-emailChangeGap).Unix())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id=?)", userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
		return errEmailTooSoon
	}
	return nil
}

// pruneEmailConfirmations drops rows older than the limits look at.
func (s *Store) pruneEmailConfirmations(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM email_confirmations WHERE created_at<?", now.Add(-emailConfirmKeep).Unix())
	return err
}
