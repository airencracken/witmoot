package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/airencracken/comfylib/join"
)

type Mode string

const (
	ModePersonal Mode = "personal"
	ModePrivate  Mode = "private"
	ModeOpen     Mode = "open"
)

func (m Mode) Valid() bool { return m == ModePersonal || m == ModePrivate || m == ModeOpen }
func (m Mode) Label() string {
	switch m {
	case ModePersonal:
		return "Personal"
	case ModeOpen:
		return "Open"
	default:
		return "Private"
	}
}

var errMode = errors.New("choose Personal, Private, or Open")

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readMode(ctx context.Context, q rowQuerier) (Mode, error) {
	var mode Mode
	if err := q.QueryRowContext(ctx, "SELECT mode FROM settings WHERE id = 1").Scan(&mode); err != nil {
		return "", err
	}
	if !mode.Valid() {
		return "", errMode
	}
	return mode, nil
}

func (s *Store) Mode(ctx context.Context) (Mode, error) { return readMode(ctx, s.db) }

// Access is who may use the site and who may join it: the mode and the two
// request options, each of which applies only in its own mode.
type Access struct {
	Mode Mode
	// JoinRequests lets people ask to join a Private site.
	JoinRequests bool
	// ApproveOpen makes new accounts on an Open site wait for an owner.
	ApproveOpen bool
}

// JoinMode is the comfylib sign-up mode the settings amount to. Personal
// takes no requests and refuses invitations; a valid invitation skips
// approval in every other mode.
func (a Access) JoinMode() join.Mode {
	switch {
	case a.Mode == ModePersonal:
		return join.ModeClosed
	case a.Mode == ModeOpen && a.ApproveOpen, a.Mode == ModePrivate && a.JoinRequests:
		return join.ModeRequests
	case a.Mode == ModeOpen:
		return join.ModeOpen
	}
	return join.ModeInviteOnly
}

// AcceptsRequests reports whether people without an invitation may ask to
// join now.
func (a Access) AcceptsRequests() bool { return a.JoinMode() == join.ModeRequests }

// Approval reports whether an Open site makes new accounts wait for an owner.
func (a Access) Approval() bool { return a.Mode == ModeOpen && a.ApproveOpen }

func readAccess(ctx context.Context, q rowQuerier) (Access, error) {
	var a Access
	if err := q.QueryRowContext(ctx, "SELECT mode, join_requests, approve_open FROM settings WHERE id = 1").Scan(&a.Mode, &a.JoinRequests, &a.ApproveOpen); err != nil {
		return Access{}, err
	}
	if !a.Mode.Valid() {
		return Access{}, errMode
	}
	return a, nil
}

// Access reads the mode and the request options together.
func (s *Store) Access(ctx context.Context) (Access, error) { return readAccess(ctx, s.db) }

// SetJoinOptions saves the two request options.
func (s *Store) SetJoinOptions(ctx context.Context, requests, approveOpen bool) error {
	_, err := s.db.ExecContext(ctx, "UPDATE settings SET join_requests = ?, approve_open = ? WHERE id = 1", requests, approveOpen)
	return err
}

// joinLimits reads the owners' request limits.
func (s *Store) joinLimits(ctx context.Context) (join.Limits, error) {
	var l join.Limits
	err := s.db.QueryRowContext(ctx, "SELECT join_waiting_limit, join_hourly_limit FROM settings WHERE id = 1").Scan(&l.Waiting, &l.PerHour)
	return l, err
}

// SetJoinLimits saves the owners' request limits; the next request uses them.
func (s *Store) SetJoinLimits(ctx context.Context, l join.Limits) error {
	if !l.Valid() {
		return join.ErrLimits
	}
	_, err := s.db.ExecContext(ctx, "UPDATE settings SET join_waiting_limit = ?, join_hourly_limit = ? WHERE id = 1", l.Waiting, l.PerHour)
	return err
}

func (s *Store) SetMode(ctx context.Context, mode Mode) error {
	if !mode.Valid() {
		return errMode
	}
	_, err := s.db.ExecContext(ctx, "UPDATE settings SET mode = ? WHERE id = 1", mode)
	return err
}

func (s *Store) SaveInstanceSettings(ctx context.Context, mode Mode, branding SiteBranding) error {
	return s.saveInstanceSettings(ctx, mode, nil, &branding)
}

// saveInstanceSettings saves the mode with, when given, the request options
// and the branding, all or nothing.
func (s *Store) saveInstanceSettings(ctx context.Context, mode Mode, options *Access, branding *SiteBranding) error {
	if !mode.Valid() {
		return errMode
	}
	var cleaned SiteBranding
	if branding != nil {
		var err error
		if cleaned, err = cleanBranding(*branding); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, "UPDATE settings SET mode = ? WHERE id = 1", mode); err != nil {
		return err
	}
	if options != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE settings SET join_requests = ?, approve_open = ? WHERE id = 1", options.JoinRequests, options.ApproveOpen); err != nil {
			return err
		}
	}
	if branding != nil {
		if err := saveBranding(ctx, tx, cleaned); err != nil {
			return fmt.Errorf("save site branding: %w", err)
		}
	}
	return tx.Commit()
}

func (a *App) settings(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, 200, a.settingsPage(r, ""))
}

func (a *App) settingsPage(r *http.Request, message string) Page {
	p := Page{Backups: a.config.Backups.Status(), View: "settings", Title: "Site settings", Saved: r.URL.Query().Get("saved") == "1", Error: message}
	if access, err := a.store.Access(r.Context()); err == nil {
		p.JoinRequests, p.ApproveOpen = access.JoinRequests, access.ApproveOpen
	}
	p.JoinLimits = a.joinLimitsForm(r, "", r.URL.Query().Get("saved") == "limits")
	var err error
	if p.JoinMailNote, p.JoinMailConfirm, err = a.joinMailNote(r); err != nil {
		slog.Error("check request emails", "error", err)
	}
	return p
}

// settingsDraft redisplays a rejected settings form with what was submitted.
// Other forms on the page, such as image uploads, show the saved values.
func (a *App) settingsDraft(r *http.Request, message string) Page {
	page := a.settingsPage(r, message)
	if _, submitted := r.PostForm["site_name"]; submitted {
		page.BrandingDraft = true
		page.ShowVersion = r.PostForm.Get("show_version") == "1"
		page.Name = r.PostForm.Get("site_name")
		page.SourceURL = r.PostForm.Get("source_url")
		page.WelcomeTitle = r.PostForm.Get("welcome_title")
		page.WelcomeText = r.PostForm.Get("welcome_text")
		page.HouseRules = r.PostForm.Get("house_rules")
		page.OwnerContact = r.PostForm.Get("owner_contact")
		page.Palette = r.PostForm.Get("palette")
	}
	if _, submitted := r.PostForm["join_options"]; submitted {
		page.JoinRequests = r.PostForm.Get("join_requests") == "1"
		page.ApproveOpen = r.PostForm.Get("approve_open") == "1"
	}
	return page
}

func (a *App) saveSettings(w http.ResponseWriter, r *http.Request) {
	mode := Mode(r.PostForm.Get("mode"))
	if !mode.Valid() {
		a.render(w, r, 422, a.settingsDraft(r, errMode.Error()))
		return
	}
	// A form without the request options, such as an older page, leaves
	// them as they are.
	var options *Access
	if _, submitted := r.PostForm["join_options"]; submitted {
		options = &Access{JoinRequests: r.PostForm.Get("join_requests") == "1", ApproveOpen: r.PostForm.Get("approve_open") == "1"}
	}
	if _, hasBranding := r.PostForm["site_name"]; hasBranding {
		branding := SiteBranding{
			ShowVersion: r.PostForm.Get("show_version") == "1",
			Name:        r.PostForm.Get("site_name"), SourceURL: r.PostForm.Get("source_url"),
			WelcomeTitle: r.PostForm.Get("welcome_title"), WelcomeText: r.PostForm.Get("welcome_text"),
			HouseRules: r.PostForm.Get("house_rules"), OwnerContact: r.PostForm.Get("owner_contact"),
			Palette: r.PostForm.Get("palette"),
		}
		if err := a.store.saveInstanceSettings(r.Context(), mode, options, &branding); err != nil {
			a.render(w, r, 422, a.settingsDraft(r, err.Error()))
			return
		}
	} else if err := a.store.saveInstanceSettings(r.Context(), mode, options, nil); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/settings?saved=1")
}
