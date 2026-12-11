package forum

import (
	"context"
	"database/sql"
	"errors"

	"github.com/airencracken/comfylib/analytics"
	"github.com/airencracken/comfylib/join"
	comfypassword "github.com/airencracken/comfylib/password"
	"net/http"
	"strings"
	"time"

	"github.com/airencracken/comfylib/token"
	"golang.org/x/crypto/bcrypt"
)

func (a *App) loginForm(w http.ResponseWriter, r *http.Request) {
	if state(r).User != nil {
		a.redirect(w, r, "/")
		return
	}
	a.render(w, r, 200, Page{View: "login", Title: "Welcome back"})
}

func (a *App) joinForm(w http.ResponseWriter, r *http.Request) {
	if state(r).User != nil {
		a.redirect(w, r, "/")
		return
	}
	if state(r).Mode == ModePersonal {
		a.fail(w, r, 403, "This is a personal board. New accounts and invitations are disabled.")
		return
	}
	invite := r.URL.Query().Get("invite")
	// With approval on, an Open site's new accounts start as requests; an
	// invitation still makes an account at once.
	if invite == "" && state(r).Approval {
		a.redirect(w, r, joinPrefix)
		return
	}
	a.render(w, r, 200, Page{View: "join", Title: "Make yourself at home", Invitation: invite})
}

func (a *App) authAllowed(w http.ResponseWriter, r *http.Request) bool {
	if state(r).User != nil {
		a.redirect(w, r, "/")
		return false
	}
	if !a.limiter.allow(a.rateKey(r)) {
		a.countSecurity(r, analytics.RecordRateLimited)
		w.Header().Set("Retry-After", "900")
		a.fail(w, r, 429, "Too many attempts. Take a little break and try again in 15 minutes.")
		return false
	}
	return true
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	if !a.authAllowed(w, r) {
		return
	}
	name, password := strings.TrimSpace(r.PostForm.Get("username")), r.PostForm.Get("password")
	user, hash, err := a.store.checkPassword(r.Context(), name, password, a.dummyHash)
	// A pending account never gets a session: its password opens the
	// waiting page. One that expired before the sweep fails like a wrong
	// password.
	if errors.Is(err, join.ErrPending) && a.joinPages.SignedIn(w, r, user.ID) == nil {
		a.limiter.refund(a.rateKey(r))
		return
	}
	if err != nil && !errors.Is(err, errSignIn) && !errors.Is(err, join.ErrPending) {
		a.serverError(w, r, err)
		return
	}
	if err != nil {
		a.countSecurity(r, analytics.RecordFailedSignIn)
		a.render(w, r, 422, Page{View: "login", Title: "Welcome back", Username: name, Error: "That username and password did not match. Give it another try."})
		return
	}
	if user.Suspended {
		a.render(w, r, 403, Page{View: "login", Title: "Welcome back", Username: name, Error: errSuspended.Error()})
		return
	}
	if state(r).Mode == ModePersonal && user.Role != "owner" {
		a.render(w, r, 403, Page{View: "login", Title: "Welcome back", Username: name, Error: errPersonal.Error()})
		return
	}
	if a.finishFirstFactor(w, r, user.ID, hash) {
		return
	}
	a.limiter.refund(a.rateKey(r))
	a.signIn(w, r, user.ID)
}

// errSignIn is every wrong username or password, told apart from nothing.
var errSignIn = errors.New("username and password do not match")

// checkPassword is Witmoot's username and password check. It compares
// against a dummy hash for unknown names, so timing reveals nothing, and
// returns join.ErrPending, with the account, for a request to join whose
// password matched. Every other failure is errSignIn.
func (s *Store) checkPassword(ctx context.Context, name, password, dummyHash string) (User, string, error) {
	user, hash, err := s.Credentials(ctx, name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return User{}, "", err
	}
	if errors.Is(err, sql.ErrNoRows) {
		hash = dummyHash
	}
	check := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
	if err != nil || check != nil || !comfypassword.Fits(password) {
		return User{}, "", errSignIn
	}
	if user.AwaitingApproval {
		return user, "", join.ErrPending
	}
	return user, hash, nil
}

func (a *App) join(w http.ResponseWriter, r *http.Request) {
	if !a.authAllowed(w, r) {
		return
	}
	if state(r).Mode == ModePersonal {
		a.fail(w, r, 403, "This is a personal board. New accounts and invitations are disabled.")
		return
	}
	name, password, invite := strings.TrimSpace(r.PostForm.Get("username")), r.PostForm.Get("password"), strings.TrimSpace(r.PostForm.Get("invite"))
	p := Page{View: "join", Title: "Make yourself at home", Username: name, Invitation: invite}
	p.Error = ValidateCredentials(name, password)
	if invite == "" && state(r).Approval {
		p.Error = errApproval.Error()
	} else if (invite != "" || state(r).Mode != ModeOpen) && !validToken(invite) {
		if invite != "" {
			a.countSecurity(r, analytics.RecordRejectedToken)
		}
		p.Error = "You will need an invitation from the owner to join."
	}
	if p.Error != "" {
		a.render(w, r, 422, p)
		return
	}
	hash, err := HashPassword(password)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	inviteHash := ""
	if invite != "" {
		inviteHash = token.Hash(invite)
	}
	id, err := a.store.Register(r.Context(), name, hash, inviteHash)
	if errors.Is(err, errPersonal) {
		a.fail(w, r, 403, err.Error())
		return
	}
	if errors.Is(err, errUsernameTaken) || errors.Is(err, errInvitation) || errors.Is(err, errApproval) {
		if errors.Is(err, errInvitation) {
			a.countSecurity(r, analytics.RecordRejectedToken)
		}
		p.Error = err.Error()
		a.render(w, r, 422, p)
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.signIn(w, r, id)
}

func (a *App) signIn(w http.ResponseWriter, r *http.Request, userID int64) {
	if err := a.startSession(w, r, userID); err != nil {
		a.storeError(w, r, err)
		return
	}
	a.redirect(w, r, "/")
}

const sessionLifetime = 7 * 24 * time.Hour

// startSession issues a fresh session and CSRF cookie without redirecting, so
// a password change can sign the caller back in on the page it started from.
func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	session, hash := token.New()
	if err := a.store.NewSession(r.Context(), hash, userID, time.Now().Add(sessionLifetime)); err != nil {
		return err
	}
	a.setSessionCookies(w, session)
	return nil
}

func (a *App) setSessionCookies(w http.ResponseWriter, session string) {
	a.cookie(w, "session", session, int(sessionLifetime.Seconds()))
	a.cookie(w, "csrf", sessionCSRFToken(session), 86400)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(a.cookieName("session")); err == nil {
		if err := a.store.DeleteSession(r.Context(), token.Hash(c.Value)); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	csrf, _ := token.New()
	a.cookie(w, "session", "", -1)
	a.cookie(w, "csrf", csrf, 86400)
	a.redirect(w, r, "/")
}
