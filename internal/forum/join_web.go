// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"github.com/airencracken/comfylib/displaytime"
	"github.com/airencracken/comfylib/join"
)

// joinPrefix is where the request form and the waiting page live.
const joinPrefix = "/ask"

// usernameHint describes the username rule on every sign-up form.
const usernameHint = "3–24 letters, numbers, underscores, or dashes."

// errUsernameRule is registration's own refusal, shown on the request form.
const errUsernameRule = userError(usernameProblem)

// joinViaLabels names how requests came in on the owners' queue.
var joinViaLabels = map[string]string{"form": "Ask to join page"}

// isJoinPath reports whether a path belongs to the request pages, which
// carry comfylib's own CSRF token instead of Witmoot's.
func isJoinPath(path string) bool {
	return path == joinPrefix || strings.HasPrefix(path, joinPrefix+"/")
}

func (s *Store) joinSecret(ctx context.Context) ([]byte, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT join_secret FROM settings WHERE id = 1").Scan(&raw); err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(raw)
	if err != nil || len(secret) < 32 {
		return nil, errors.New("the join ticket secret in the settings table is missing or malformed")
	}
	return secret, nil
}

// setupJoin connects comfylib join to the users table, the settings and the
// mailer, and mounts the request pages.
func (a *App) setupJoin(mux *http.ServeMux) error {
	secret, err := a.store.joinSecret(context.Background())
	if err != nil {
		return err
	}
	requests, err := join.New(join.Config{
		Store: a.store.JoinStore(),
		Mode: func(ctx context.Context) (join.Mode, error) {
			access, err := a.store.Access(ctx)
			return access.JoinMode(), err
		},
		Hash: HashPassword,
		Username: func(name string) error {
			if !usernamePattern.MatchString(name) {
				return errUsernameRule
			}
			return nil
		},
		Secret: secret,
		Limits: a.store.joinLimits,
		Taken:  errUsernameTaken.Error(),
		Notify: a.notifyOwners,
		Now:    a.clock,
	})
	if err != nil {
		return err
	}
	pages, err := requests.Pages(join.PagesConfig{
		Prefix: joinPrefix, SignIn: "/login", Cookie: "witmoot", Secure: a.config.SecureCookies,
		RateKey: a.rateKey, UsernameHint: usernameHint, Layout: a.joinLayout,
	})
	if err != nil {
		return err
	}
	a.joinRequests, a.joinPages = requests, pages
	mux.Handle(joinPrefix, pages)
	mux.Handle(joinPrefix+"/", pages)
	mux.HandleFunc("POST /members/requests", a.owner(a.decideJoinRequest))
	mux.HandleFunc("POST /settings/join-limits", a.owner(a.saveJoinLimits))
	return nil
}

// joinLayout draws the request form and waiting page inside Witmoot's own.
func (a *App) joinLayout(w http.ResponseWriter, r *http.Request, status int, title string, content template.HTML) {
	a.render(w, r, status, Page{View: "ask", Title: title, JoinContent: content})
}

// redirectPending sends a browser holding a pending account's waiting
// ticket to the waiting page. Every route that finds nobody signed in asks
// it first.
func (a *App) redirectPending(w http.ResponseWriter, r *http.Request) bool {
	return a.joinPages != nil && a.joinPages.RedirectPending(w, r)
}

// notifyOwners emails each owner with a confirmed address about a new
// request, when mail and the public address are configured. One email goes
// out per owner per request; a failure is logged and the request stands.
func (a *App) notifyOwners(ctx context.Context, request join.Request) error {
	if !a.mailer.Enabled() || a.config.BaseURL == "" {
		return nil
	}
	owners, err := collect(ctx, a.store.db, `SELECT email, timezone FROM users
		WHERE role = 'owner' AND deleted = 0 AND suspended = 0 AND join_nonce IS NULL AND email <> '' AND confirmed_email = email ORDER BY id`, nil,
		func(rows *sql.Rows) (owner [2]string, err error) {
			return owner, rows.Scan(&owner[0], &owner[1])
		})
	if err != nil {
		return err
	}
	if len(owners) == 0 {
		return nil
	}
	waiting, err := a.joinRequests.Count(ctx)
	if err != nil {
		return err
	}
	site := a.config.Name
	if brand, err := a.store.LoadBranding(ctx, SiteBranding{Name: a.config.Name}); err == nil && brand.Name != "" {
		site = brand.Name
	}
	var failed []error
	for _, owner := range owners {
		message, err := join.OwnerMail(join.Mail{To: owner[0], Site: site, Queue: a.config.BaseURL + "/members#requests",
			Request: request, Waiting: waiting, Times: displaytime.New(owner[1])})
		if err == nil {
			err = a.mailer.Send(ctx, message)
		}
		if err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// Notes for an owner on how they hear about requests.
const (
	joinNoMail        = "This server sends no email, so new requests show only in the badge and the queue on Members."
	joinUnconfirmed   = "Request emails go only to confirmed addresses, and yours is not confirmed, so you will not get them."
	joinConfirmAnchor = "/account#account-digest"
)

// joinMailNote tells the viewing owner, while the site takes requests, when
// they will not be emailed about them: the server sends no request email at
// all, or their own address is not confirmed. It reports whether to link to
// where they confirm it.
func (a *App) joinMailNote(r *http.Request) (string, bool, error) {
	access, err := a.store.Access(r.Context())
	if err != nil || !access.AcceptsRequests() {
		return "", false, err
	}
	if !a.mailer.Enabled() || a.config.BaseURL == "" {
		return joinNoMail, false, nil
	}
	e, err := a.store.emailState(r.Context(), state(r).User.ID, a.clock())
	if err != nil || e.Confirmed {
		return "", false, err
	}
	return joinUnconfirmed, true, nil
}

// joinQueue draws the owners' queue for the members page, or nothing when
// the site takes no requests and none are waiting.
func (a *App) joinQueue(r *http.Request, notice string) (template.HTML, error) {
	ctx := r.Context()
	list, err := a.joinRequests.List(ctx)
	if err != nil {
		return "", err
	}
	access, err := a.store.Access(ctx)
	if err != nil {
		return "", err
	}
	if len(list) == 0 && !access.AcceptsRequests() && notice == "" {
		return "", nil
	}
	paused, err := a.joinRequests.Paused(ctx)
	if err != nil {
		return "", err
	}
	times := displaytime.New("")
	if user := state(r).User; user != nil {
		times = displaytime.New(user.Timezone)
	}
	return join.Queue{Requests: list, Action: "/members/requests", CSRFField: "csrf", CSRF: state(r).CSRF,
		Labels: joinViaLabels, Now: a.clock(), Times: times, Notice: notice, Paused: paused}.HTML(), nil
}

// decideJoinRequest applies an owner's Approve or Decline. A request that is
// gone, answered, expired, or a key naming anything but a pending account
// changes nothing.
func (a *App) decideJoinRequest(w http.ResponseWriter, r *http.Request) {
	d, err := join.ParseDecision(r.PostForm)
	if err == nil {
		err = a.joinRequests.Decide(r.Context(), d, state(r).User.ID)
	}
	switch {
	case errors.Is(err, join.ErrDecision), errors.Is(err, join.ErrNotFound):
		a.renderMembers(w, r, http.StatusConflict, Page{JoinNotice: "That request is no longer waiting."})
	case err != nil:
		a.serverError(w, r, err)
	case d.Action == join.Approve:
		a.redirect(w, r, "/members?saved=join-approved#requests")
	default:
		a.redirect(w, r, "/members?saved=join-declined#requests")
	}
}

// joinLimitsForm draws the owners' limits form for the settings page.
func (a *App) joinLimitsForm(r *http.Request, problem string, saved bool) template.HTML {
	limits, err := a.store.joinLimits(r.Context())
	if err != nil {
		slog.Error("read join limits", "error", err)
		limits = join.DefaultLimits()
	}
	notice := ""
	if saved {
		notice = "The limits are saved. The next request uses them."
	}
	return join.LimitsForm{Action: "/settings/join-limits", CSRFField: "csrf", CSRF: state(r).CSRF, Limits: limits, Error: problem, Notice: notice}.HTML()
}

func (a *App) saveJoinLimits(w http.ResponseWriter, r *http.Request) {
	limits, err := join.ParseLimitsForm(r.PostForm)
	if err == nil {
		err = a.store.SetJoinLimits(r.Context(), limits)
	}
	if errors.Is(err, join.ErrLimits) {
		p := a.settingsPage(r, "")
		p.JoinLimits = a.joinLimitsForm(r, join.ErrLimits.Error(), false)
		a.render(w, r, http.StatusUnprocessableEntity, p)
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/settings?saved=limits#join-limits")
}

// joinRecord draws how a member joined, for their entry on the members page.
func joinRecord(m MemberReset, approver string, times displaytime.Formatter) template.HTML {
	return join.Record{Request: m.joinRequest(), Approver: approver, Times: times}.HTML()
}
