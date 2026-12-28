// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/airencracken/comfylib/connect"
	"github.com/airencracken/comfylib/token"
	"github.com/airencracken/comfylib/ui"
)

const connectClosed = connect.Problem("This account can no longer sign in. Contact a site owner.")

// setupConnect lets members connect Overlook with one approval instead of a
// copied key. The middleware leaves these paths' form checks to the provider.
func (a *App) setupConnect(mux *http.ServeMux) error {
	provider, err := connect.NewProvider(connect.Config{
		App: "witmoot", Scopes: apiScopes.Scopes(),
		Member: func(r *http.Request) (connect.Member, bool) {
			u := state(r).User
			if u == nil {
				return connect.Member{}, false
			}
			return connect.Member{ID: u.ID, Name: u.Username}, true
		},
		CSRF: func(r *http.Request) (string, string) { return "csrf", state(r).CSRF },
		CheckCSRF: func(r *http.Request) bool {
			return len(r.PostForm["csrf"]) == 1 && token.Equal(r.PostForm.Get("csrf"), state(r).CSRF)
		},
		Prompt: a.connectPrompt,
		Confirm: func(r *http.Request, m connect.Member, password string) error {
			return connectProblem(a.confirmKeyPassword(r.Context(), m.ID, m.Name, password))
		},
		Mint: a.connectMint, Stamp: a.store.keyStamp, End: a.store.endAPIKey,
		SignIn: "/login", Cookie: "witmoot",
		Secure:    func(*http.Request) bool { return a.config.SecureCookies },
		PlainHTTP: a.config.PlainHTTP,
		Page: connect.Page{
			Stylesheets: []string{"/static/style.css", "/static/comfyware/accounts.css", "/static/comfyware/components.css", "/static/comfyware/palettes.css"},
			Palette: func(r *http.Request) ui.Palette {
				brand, _ := a.store.LoadBranding(r.Context(), SiteBranding{}) // the default palette will do
				return sitePalette(brand.Palette)
			},
		},
		Now: a.clock,
	})
	if err != nil {
		return err
	}
	a.connect = provider
	mux.Handle(connect.Path, provider)
	mux.Handle(connect.Path+"/", provider)
	return nil
}

// resumeConnect returns a member who had to sign in first to the approval
// page. Home asks it, because every sign-in ends there: password, second
// factor, community sign-in, reset and new account. Opening the approval page
// forgets the way back, so this happens once.
func (a *App) resumeConnect(w http.ResponseWriter, r *http.Request) bool {
	target := a.connect.AfterSignIn(r, "/")
	if state(r).User == nil || target == "/" {
		return false
	}
	a.redirect(w, r, target)
	return true
}

// connectProblem marks errors written for the member as such.
func connectProblem(err error) error {
	var shown userError
	if errors.As(err, &shown) {
		return connect.Problem(shown.Error())
	}
	return err
}

func (a *App) connectPrompt(r *http.Request, m connect.Member) (connect.Prompt, error) {
	if !state(r).canRead() {
		return connect.Prompt{Blocked: personalAPI}, nil
	}
	count, err := a.store.apiKeyCount(r.Context(), m.ID)
	if err != nil {
		return connect.Prompt{}, err
	}
	if count >= apiKeyLimit {
		return connect.Prompt{Blocked: errAPIKeyLimit.Error(), LinkURL: "/account#account-api-keys", LinkLabel: "Review your API keys"}, nil
	}
	return connect.Prompt{Password: true}, nil
}

// connectMint makes the key for a member who approved, checking the account
// again: it may have been suspended or deleted since.
func (a *App) connectMint(ctx context.Context, member int64, label string) (username, key string, err error) {
	user, err := a.store.UserByID(ctx, member)
	if err == nil {
		key, err = a.store.createAPIKey(ctx, member, label, a.clock())
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errSuspended) {
		return "", "", connectClosed
	}
	if err != nil {
		return "", "", connectProblem(err)
	}
	return user.Username, key, nil
}
