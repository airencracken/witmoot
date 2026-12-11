package forum

import (
	"errors"
	"fmt"
	"github.com/airencracken/comfylib/analytics"
	"github.com/airencracken/comfylib/displaytime"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/airencracken/comfylib/smtp"
	"github.com/airencracken/comfylib/token"
	"golang.org/x/crypto/bcrypt"
)

// ResetLinkTTL is how long an owner-issued reset link stays valid, from the
// web or the admin view.
const ResetLinkTTL = 24 * time.Hour

// resetURL is the link an owner hands to a member, or mails when a relay is
// configured.
func (a *App) resetURL(r *http.Request, token string) string {
	return a.origin(r) + "/reset/" + token
}

// siteName is the configured board name, preferring the saved branding.
func (a *App) siteName(r *http.Request) string {
	brand, err := a.store.LoadBranding(r.Context(), SiteBranding{Name: a.config.Name})
	if err == nil && brand.Name != "" {
		return brand.Name
	}
	return a.config.Name
}

func (a *App) accountPage(r *http.Request, message, notice, email string) Page {
	page := Page{View: "account", Title: "Your account", Error: message, Notice: notice, Email: email, MailEnabled: a.mailer.Enabled()}
	if user := state(r).User; user != nil {
		page.AnimateAvatars, _ = a.store.AnimateAvatars(r.Context(), user.ID)
		page.TimezoneInput = displayTimezone(user.Timezone).String()
		if enabled, err := a.store.mentionsEnabled(r.Context(), user.ID); err == nil {
			page.MentionsOff = !enabled
		}
		page.DigestAvailable = a.digestAvailable()
		page.APIScopes = apiScopes.Scopes()
		if keys, err := a.store.apiKeys(r.Context(), user.ID); err == nil {
			page.APIKeys = keys
		}
		if e, err := a.store.emailState(r.Context(), user.ID, a.clock()); err == nil {
			page.EmailState = e
		}
		if digest, err := a.store.digestSchedule(r.Context(), user.ID); err == nil {
			page.Digest = digest
		}
		if has, err := a.store.HasAvatar(r.Context(), user.ID); err == nil {
			page.HasAvatar = has
		}
	}
	return page
}

func (a *App) account(w http.ResponseWriter, r *http.Request) {
	notice, keysStillWork := "", 0
	switch r.URL.Query().Get("saved") {
	case "password":
		notice = "Your password has been changed. Other devices have been signed out."
		// Keys are kept on a password change the member made themselves; say
		// how many still work so they can revoke any they doubt.
		if n, err := a.store.apiKeyCount(r.Context(), state(r).User.ID); err == nil && n > 0 {
			keys := "1 API key still works"
			if n > 1 {
				keys = fmt.Sprintf("%d API keys still work", n)
			}
			notice += " " + keys + "."
			keysStillWork = n
		}
	case "email":
		notice = "Your email address has been saved."
	case "avatar":
		notice = "Your avatar has been saved."
	case "animation":
		notice = "Your avatar animation preference has been saved."
	case "avatar-settings":
		notice = "Your avatar settings have been saved."
	case "timezone":
		notice = "Your display timezone has been saved."
	case "mentions":
		notice = "Your mention setting has been saved."
	case "digest":
		notice = "Your weekly digest setting has been saved."
	case "digest-confirm", "email-confirm", "confirm-sent":
		notice = "We sent a confirmation link to your email address. Digests start once you open it."
	case "key-revoked":
		notice = "The API key has been revoked. Anything using it can no longer read your unread list."
	case "digest-pending":
		notice = "Your weekly digest setting has been saved. Open the confirmation link we sent to start receiving it."
	}
	page := a.accountPage(r, "", notice, state(r).User.Email)
	page.KeysStillWork = keysStillWork
	a.render(w, r, 200, page)
}

// changePassword is the signed-in member's own change form. It asks for the
// current password and signs every other device out afterwards.
func (a *App) changePassword(w http.ResponseWriter, r *http.Request) {
	user := *state(r).User
	_, hash, err := a.store.Credentials(r.Context(), user.Username)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(r.PostForm.Get("current_password"))); err != nil {
		a.render(w, r, 403, a.accountPage(r, "That is not your current password.", "", user.Email))
		return
	}
	password, confirm := r.PostForm.Get("password"), r.PostForm.Get("confirm_password")
	if message := ValidatePassword(password); message != "" {
		a.render(w, r, 422, a.accountPage(r, message, "", user.Email))
		return
	}
	if password != confirm {
		a.render(w, r, 422, a.accountPage(r, "The two passwords do not match.", "", user.Email))
		return
	}
	newHash, err := HashPassword(password)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if err := a.store.ChangePassword(r.Context(), user.ID, newHash); err != nil {
		a.serverError(w, r, err)
		return
	}
	if err := a.startSession(w, r, user.ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/account?saved=password")
}

func (a *App) saveEmail(w http.ResponseWriter, r *http.Request) {
	user := *state(r).User
	email := strings.TrimSpace(r.PostForm.Get("email"))
	if !validEmail(email) {
		a.render(w, r, 422, a.accountPage(r, "That does not look like an email address.", "", email))
		return
	}
	if err := a.store.changeEmail(r.Context(), user.ID, email, a.clock()); errors.Is(err, errEmailTooSoon) {
		a.render(w, r, http.StatusTooManyRequests, a.accountPage(r, err.Error(), "", user.Email))
		return
	} else if err != nil {
		a.serverError(w, r, err)
		return
	}
	// A new address with the digest on needs confirming before any digest
	// goes to it; the database dropped the old confirmation with the change.
	if digest, err := a.store.digestSchedule(r.Context(), user.ID); err == nil && digest.Enabled && email != "" && a.digestAvailable() {
		if sent, err := a.sendEmailConfirmation(r, user.ID); err == nil && sent != "" {
			a.redirect(w, r, "/account?saved=email-confirm")
			return
		}
	}
	a.redirect(w, r, "/account?saved=email")
}

// resetForm shows the new-password form for a valid link, without spending it.
func (a *App) resetForm(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("token")
	page := Page{View: "reset", Title: "Choose a new password", ResetToken: code}
	if !validToken(code) {
		a.countSecurity(r, analytics.RecordRejectedToken)
		page.Error = errAuthToken.Error()
		a.render(w, r, 400, page)
		return
	}
	user, err := a.store.AuthTokenValid(r.Context(), token.Hash(code), TokenPasswordReset, time.Now())
	if err != nil {
		if errors.Is(err, errAuthToken) {
			a.countSecurity(r, analytics.RecordRejectedToken)
			page.Error = errAuthToken.Error()
			a.render(w, r, 400, page)
			return
		}
		a.serverError(w, r, err)
		return
	}
	page.ResetUser = user.Username
	a.render(w, r, 200, page)
}

// resetPassword redeems a link. The password is validated before the token is
// spent, so a rejected form can be corrected and resubmitted.
func (a *App) resetPassword(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("token")
	page := Page{View: "reset", Title: "Choose a new password", ResetToken: code}
	renderErr := func(status int, message string) {
		page.Error = message
		a.render(w, r, status, page)
	}
	if !validToken(code) {
		a.countSecurity(r, analytics.RecordRejectedToken)
		renderErr(400, errAuthToken.Error())
		return
	}
	// Check before the expensive password hash, then recheck while consuming
	// the token in the same transaction as the password and session changes.
	user, err := a.store.AuthTokenValid(r.Context(), token.Hash(code), TokenPasswordReset, time.Now())
	if err != nil {
		if errors.Is(err, errAuthToken) {
			a.countSecurity(r, analytics.RecordRejectedToken)
			renderErr(400, errAuthToken.Error())
			return
		}
		a.serverError(w, r, err)
		return
	}
	page.ResetUser = user.Username
	password, confirm := r.PostForm.Get("password"), r.PostForm.Get("confirm_password")
	if message := ValidatePassword(password); message != "" {
		renderErr(422, message)
		return
	}
	if password != confirm {
		renderErr(422, "The two passwords do not match.")
		return
	}
	hash, err := HashPassword(password)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	user, err = a.store.ResetPassword(r.Context(), token.Hash(code), hash, time.Now())
	if err != nil {
		if errors.Is(err, errAuthToken) {
			a.countSecurity(r, analytics.RecordRejectedToken)
			page.ResetUser = ""
			renderErr(400, errAuthToken.Error())
			return
		}
		a.serverError(w, r, err)
		return
	}
	if a.finishFirstFactor(w, r, user.ID, hash) {
		return
	}
	if err := a.startSession(w, r, user.ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/")
}

func (a *App) renderMembers(w http.ResponseWriter, r *http.Request, status int, p Page) {
	members, err := a.store.Members(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	times := displaytime.New(state(r).User.Timezone)
	for i := range members {
		members[i].JoinRecord = joinRecord(members[i], members[i].joinApproverName, times)
	}
	if p.JoinQueue, err = a.joinQueue(r, p.JoinNotice); err != nil {
		a.serverError(w, r, err)
		return
	}
	if p.JoinMailNote, p.JoinMailConfirm, err = a.joinMailNote(r); err != nil {
		a.serverError(w, r, err)
		return
	}
	p.View, p.Title, p.Members, p.MailEnabled = "members", "Members", members, a.mailer.Enabled()
	a.render(w, r, status, p)
}

func (a *App) members(w http.ResponseWriter, r *http.Request) {
	notice := ""
	switch r.URL.Query().Get("saved") {
	case "link-revoked":
		notice = "The reset link was cancelled. It can no longer be used."
	case "avatar-removed":
		notice = "The avatar was removed."
	case "suspend":
		notice = "The member was suspended and signed out."
	case "restore":
		notice = "The member can sign in again."
	}
	joinNotice := ""
	switch r.URL.Query().Get("saved") {
	case "join-approved":
		joinNotice = "The request was approved. They can sign in now."
	case "join-declined":
		joinNotice = "The request was declined and deleted."
	}
	a.renderMembers(w, r, 200, Page{Notice: notice, JoinNotice: joinNotice})
}

// createResetLink issues a single-use link for one member. The owner can copy
// it, or have Witmoot email it when a relay is configured.
func (a *App) createResetLink(w http.ResponseWriter, r *http.Request) {
	target, err := a.store.UserByID(r.Context(), pathID(r))
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	code, hash := token.New()
	if err := a.store.CreateAuthToken(r.Context(), target.ID, TokenPasswordReset, hash, time.Now().Add(ResetLinkTTL)); err != nil {
		a.storeError(w, r, err)
		return
	}
	p := Page{ResetLink: a.resetURL(r, code), ResetFor: target.Username}
	if r.PostForm.Get("email") == "1" {
		site := a.siteName(r)
		switch {
		case !a.mailer.Enabled():
			p.Error = "Mail is not configured on this server. Copy the link and share it yourself."
		case target.Email == "":
			p.Error = target.Username + " has no email address on file. Copy the link and share it yourself."
		default:
			if err := a.mailer.Send(r.Context(), ResetMessage(target, site, p.ResetLink, ResetLinkTTL)); err != nil {
				slog.Error("send reset link", "user", target.ID, "error", err)
				p.Error = "The link was created, but the email could not be sent. Copy the link and share it yourself."
			} else {
				p.ResetEmailed = true
			}
		}
	}
	a.renderMembers(w, r, 200, p)
}

func (a *App) revokeResetLink(w http.ResponseWriter, r *http.Request) {
	if err := a.store.DeleteAuthTokensForUser(r.Context(), pathID(r), TokenPasswordReset); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/members?saved=link-revoked")
}

// ResetMessage is the email a member receives with a reset link. The web and
// the admin view both use it, so the wording and stated expiry cannot drift
// from the link they send.
func ResetMessage(to User, site, link string, ttl time.Duration) smtp.Message {
	return smtp.Message{To: to.Email, Subject: "Choose a new password for " + site, Body: fmt.Sprintf(`Hello %s,

An owner of %s made a link so you can choose a new password. Open it here:

%s

The link works once and expires in %s.

If you did not ask for this, you can ignore this message: your password has not changed.
`, to.Username, site, link, HumanDuration(ttl))}
}

// HumanDuration renders a coarse duration for prose.
func HumanDuration(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		days := int(d.Hours() / 24)
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	case d >= time.Hour:
		hours := int(d.Hours())
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	default:
		minutes := int(d.Minutes())
		if minutes <= 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", minutes)
	}
}
