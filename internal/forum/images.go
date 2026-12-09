package forum

import (
	"context"
	"database/sql"
	"errors"
	"github.com/airencracken/comfylib/ui"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"witmoot/internal/imvault"
)

const maxImages = 4

func (a *App) imageAccount(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		a.fail(w, r, 503, "Image integration is not configured. Ask the owner to connect an Imvault server.")
		return
	}
	a.render(w, r, 200, Page{View: "image-account", Title: "Your Imvault connection", Saved: r.URL.Query().Get("saved") == "1"})
}

func (a *App) connectImages(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		a.fail(w, r, 503, "Image integration is not configured.")
		return
	}
	token := strings.TrimSpace(r.PostForm.Get("api_key"))
	valid := len(token) > 0 && len(token) <= 512
	for _, c := range token {
		if c < 33 || c > 126 {
			valid = false
		}
	}
	if !valid {
		a.render(w, r, 422, Page{View: "image-account", Title: "Your Imvault connection", Error: "Enter a valid Imvault API key."})
		return
	}
	name, err := a.vault.Connect(r.Context(), token)
	if err != nil {
		message := "That key could not connect to Imvault. Check the key and try again."
		if problem, ok := imvault.ScopeProblem(err); ok {
			message = problem
		}
		a.render(w, r, 422, Page{View: "image-account", Title: "Your Imvault connection", Error: message})
		return
	}
	encrypted, err := a.encryptImageToken(state(r).User.ID, token)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if err := a.store.ConnectImages(r.Context(), state(r).User.ID, Connection{Username: name, Server: a.vault.Base, Token: encrypted}); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/account/imvault?saved=1")
}

func (a *App) disconnectImages(w http.ResponseWriter, r *http.Request) {
	if err := a.store.DisconnectImages(r.Context(), state(r).User.ID); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/account/imvault?saved=1")
}

func (a *App) decorateImages(r *http.Request, p *Page) {
	p.ImagesEnabled = a.vault != nil
	p.ImageLinks = r.PostForm.Get("image_links")
	p.SelectedImages = make(map[string]bool)
	for _, id := range r.PostForm["image_ids"] {
		p.SelectedImages[id] = true
	}
	if a.vault == nil {
		return
	}
	p.ImageServer = a.vault.Base
	if state(r).User == nil {
		return
	}
	connection, err := a.store.Connection(r.Context(), state(r).User.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		p.ImageError = "Your Imvault connection could not be loaded."
		return
	}
	if connection.Server != a.vault.Base {
		return
	}
	p.ImageConnected, p.ImageUsername = true, connection.Username
	if p.View != "compose" && p.View != "topic" {
		return
	}
	if !p.CanPost {
		return
	}
	p.LibraryPicking = true
	carryImageSelection(p, r.PostForm["image_ids"])
	if r.PostForm.Get("load_images") != "1" {
		return
	}
	token, err := a.imageToken(r.Context(), state(r).User.ID)
	if err != nil {
		p.ImageError = "Reconnect your Imvault account to use your images."
		return
	}
	p.Query = strings.TrimSpace(r.PostForm.Get("q"))
	if len(p.Query) > 400 {
		p.ImageError = "Keep your image search to 100 characters or fewer."
		return
	}
	p.LibraryLoaded = true
	p.Library, p.LibraryMore, err = a.vault.List(r.Context(), token, p.Query, 0)
	if err != nil {
		p.ImageError = vaultProblem(err)
	}
	p.CarriedImages = nil
	carryImageSelection(p, r.PostForm["image_ids"])
}

func carryImageSelection(p *Page, ids []string) {
	p.SelectedImages = make(map[string]bool)
	for _, id := range ids {
		if !imvault.IDPattern.MatchString(id) || p.SelectedImages[id] || len(p.SelectedImages) >= maxImages {
			continue
		}
		p.SelectedImages[id] = true
		visible := false
		for _, f := range p.Library {
			if f.ID == id {
				visible = true
				break
			}
		}
		if !visible {
			p.CarriedImages = append(p.CarriedImages, id)
		}
	}
}

func (a *App) library(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		a.fail(w, r, 503, "Image integration is not configured.")
		return
	}
	token, err := a.imageToken(r.Context(), state(r).User.ID)
	if err != nil {
		a.redirect(w, r, "/account/imvault")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if len(query) > 400 || offset < 0 || offset > 100000 || offset%12 != 0 {
		a.fail(w, r, 400, "That library search is not valid.")
		return
	}
	files, more, err := a.vault.List(r.Context(), token, query, offset)
	p := Page{View: "library", Title: "Your Imvault library", Library: files, LibraryMore: more, LibraryLoaded: true, LibraryOffset: offset, Query: query, ImageServer: a.vault.Base}
	if err != nil {
		p.ImageError = vaultProblem(err)
	}
	if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Target") == "image-library" {
		p.LibraryPicking = true
		carryImageSelection(&p, r.URL.Query()["image_ids"])
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := a.templates.ExecuteTemplate(w, "image-library", p); err != nil {
			slog.Error("render image library", "error", err)
		}
		return
	}
	a.render(w, r, 200, p)
}

func (a *App) libraryImage(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		http.NotFound(w, r)
		return
	}
	token, err := a.imageToken(r.Context(), state(r).User.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// The metadata API verifies ownership before a credentialed media request.
	f, err := a.vault.CachedFile(r.Context(), token, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a.serveImage(w, r, token, f.ID, "thumb")
}

func (a *App) image(w http.ResponseWriter, r *http.Request) {
	img, token, err := a.attachmentSource(r.Context(), pathID(r), state(r).User)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a.serveImage(w, r, token, img.RemoteID, img.Rendition)
}

func (a *App) attachmentSource(ctx context.Context, id int64, reader *User) (Attachment, string, error) {
	if a.vault == nil {
		return Attachment{}, "", sql.ErrNoRows
	}
	img, err := a.store.Attachment(ctx, id, reader)
	if err != nil || img.Server != a.vault.Base {
		return Attachment{}, "", sql.ErrNoRows
	}
	token := ""
	if img.CredentialUserID.Valid {
		token, err = a.imageToken(ctx, img.CredentialUserID.Int64)
		if err != nil {
			return Attachment{}, "", err
		}
		// Reconnecting with another imvault account must not turn old image IDs into grants.
		if _, err := a.vault.CachedFile(ctx, token, img.RemoteID); err != nil {
			return Attachment{}, "", err
		}
	}
	return img, token, nil
}

func (a *App) serveImage(w http.ResponseWriter, r *http.Request, token, id, rendition string) {
	body, contentType, err := a.vault.StreamImage(r.Context(), token, id, rendition)
	if err != nil {
		http.Error(w, "This image is currently unavailable.", http.StatusBadGateway)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": "imvault-image"}))
	w.Header().Set("Cache-Control", "private, max-age=15")
	w.Header().Add("Vary", "Cookie")
	if r.Method != "HEAD" {
		if _, err := io.Copy(w, body); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

// prepareImages returns only references verified for this member. Its cleanup
// removes newly uploaded files if the post fails, never selected or linked files.
func (a *App) prepareImages(r *http.Request) ([]Attachment, func(), error) {
	noop := func() {}
	var uploads = r.MultipartForm
	count := len(r.PostForm["image_ids"]) + len(strings.Fields(r.PostForm.Get("image_links")))
	if uploads != nil {
		count += len(uploads.File["images"])
	}
	if count == 0 {
		return nil, noop, nil
	}
	if a.vault == nil {
		return nil, noop, userError("Image integration is not configured.")
	}
	if count > maxImages {
		return nil, noop, userError("Attach up to four images per post.")
	}
	token, tokenErr := a.imageToken(r.Context(), state(r).User.ID)
	if tokenErr != nil {
		token = ""
	}
	var images []Attachment
	var created []string
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, id := range created {
			if err := a.vault.Delete(ctx, token, id); err != nil {
				slog.Error("could not remove unattached imvault upload", "image_id", id, "reason", vaultProblem(err))
			}
		}
	}
	seen := make(map[string]bool)
	add := func(f imvault.File, authenticated bool) {
		if seen[f.ID] {
			return
		}
		seen[f.ID] = true
		img := Attachment{Server: a.vault.Base, RemoteID: f.ID, Name: f.Name, Rendition: f.Rendition()}
		if authenticated {
			img.CredentialUserID = sql.NullInt64{Int64: state(r).User.ID, Valid: true}
		}
		images = append(images, img)
	}
	for _, id := range r.PostForm["image_ids"] {
		if token == "" {
			return nil, cleanup, userError("Connect your Imvault account to choose images.")
		}
		f, err := a.vault.File(r.Context(), token, id)
		if problem, ok := imvault.ScopeProblem(err); ok {
			return nil, cleanup, userError(problem)
		}
		if err != nil {
			return nil, cleanup, userError("One of the chosen images is no longer in your Imvault library.")
		}
		add(f, true)
	}
	for _, link := range strings.Fields(r.PostForm.Get("image_links")) {
		id, err := a.vault.ParseLink(link)
		if err != nil {
			return nil, cleanup, userError("Paste links to images on " + a.vault.Base + ", one per line.")
		}
		if seen[id] {
			continue
		}
		if _, _, err := a.vault.Image(r.Context(), "", id, "thumb"); err == nil {
			add(imvault.File{ID: id, Name: "Image from Imvault", Kind: "animated"}, false)
			continue
		}
		if token == "" {
			return nil, cleanup, userError("That image is not public. Connect the Imvault account that owns it.")
		}
		f, err := a.vault.File(r.Context(), token, id)
		if problem, ok := imvault.ScopeProblem(err); ok {
			return nil, cleanup, userError(problem)
		}
		if err != nil {
			return nil, cleanup, userError("That image is not public or in your connected Imvault library.")
		}
		add(f, true)
	}
	if uploads != nil {
		for _, header := range uploads.File["images"] {
			if token == "" {
				return nil, cleanup, userError("Connect your Imvault account to upload images.")
			}
			if header.Size > imvault.MaxImageBytes {
				return nil, cleanup, userError("Each image must be " + ui.Size(imvault.MaxImageBytes) + " or smaller.")
			}
			file, err := header.Open()
			if err != nil {
				return nil, cleanup, userError("That image could not be read. Choose it again.")
			}
			data, err := io.ReadAll(io.LimitReader(file, imvault.MaxImageBytes+1))
			closeLogged("uploaded image", file)
			if err != nil {
				return nil, cleanup, userError("That image could not be read. Choose it again.")
			}
			f, err := a.vault.Upload(r.Context(), token, header.Filename, data)
			if err != nil {
				return nil, cleanup, uploadProblem(err)
			}
			created = append(created, f.ID)
			add(f, true)
		}
	}
	return images, cleanup, nil
}

// uploadProblem explains a refused upload to the member who sent it.
func uploadProblem(err error) error {
	if problem, ok := imvault.ScopeProblem(err); ok {
		return userError(problem)
	}
	if errors.Is(err, imvault.ErrUnavailable) {
		return userError(imvault.ErrUnavailable.Error())
	}
	return userError("Choose JPEG, PNG, WebP, or GIF images up to " + ui.Size(imvault.MaxImageBytes) + " each.")
}

// vaultProblem is the sentence to show a member when an Imvault call fails:
// what the key lacks when Imvault refused it for a missing scope, and the
// general unavailable message otherwise.
func vaultProblem(err error) string {
	if problem, ok := imvault.ScopeProblem(err); ok {
		return problem
	}
	return imvault.ErrUnavailable.Error()
}
