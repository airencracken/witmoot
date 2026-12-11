package forum

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"github.com/airencracken/comfylib/ui"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"

	"github.com/airencracken/comfylib/profileimage"
	"witmoot/internal/imvault"
)

// Avatars are stored small and square. Bounding the storage this way keeps the
// database modest and lets a 2 MiB source photo become a few kilobytes.
const (
	avatarPixels        = 256
	maxAvatarInputBytes = 2 << 20
	maxAvatarDimension  = 4096
)

// normalizeAvatarImage re-encodes any accepted image as a square PNG at a fixed
// size. Decoding and re-encoding drops any embedded metadata, and the square
// crop keeps faces from being stretched by the layout.
func normalizeAvatarImage(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > maxAvatarInputBytes {
		return nil, errAvatarTooLarge
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errAvatarFormat
	}
	if config.Width < 1 || config.Height < 1 || config.Width > maxAvatarDimension || config.Height > maxAvatarDimension || int64(config.Width)*int64(config.Height) > maxImagePixels {
		return nil, errAvatarTooBig
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errAvatarFormat
	}
	bounds := img.Bounds()
	side := bounds.Dx()
	if bounds.Dy() < side {
		side = bounds.Dy()
	}
	left := bounds.Min.X + (bounds.Dx()-side)/2
	top := bounds.Min.Y + (bounds.Dy()-side)/2
	source := image.Rect(left, top, left+side, top+side)

	scaled := image.NewNRGBA(image.Rect(0, 0, avatarPixels, avatarPixels))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), img, source, xdraw.Over, nil)

	var output bytes.Buffer
	if err := png.Encode(&output, scaled); err != nil {
		return nil, fmt.Errorf("encode PNG: %w", err)
	}
	return output.Bytes(), nil
}

// SaveAvatar normalizes and stores one account's avatar.
func (s *Store) SaveAvatar(ctx context.Context, userID int64, content []byte) error {
	animation := []byte{}
	_, format, err := image.DecodeConfig(bytes.NewReader(content))
	if err == nil && format == "gif" {
		picture, err := profileimage.Normalize(content)
		if err != nil {
			return errAvatarAnimation
		}
		if picture.Animation != nil {
			animation = picture.Animation
		}
		content = picture.Still
	}
	clean, err := normalizeAvatarImage(content)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO user_avatars(user_id, content, updated_at, animation) SELECT id, ?, ?, ? FROM users WHERE id=? AND deleted=0 AND suspended=0 AND join_nonce IS NULL
		ON CONFLICT(user_id) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at, animation = excluded.animation`,
		clean, time.Now().Unix(), animation, userID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	return err
}

// DeleteAvatar removes an account's avatar, if any.
func (s *Store) DeleteAvatar(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM user_avatars WHERE user_id = ?", userID)
	return err
}

// Avatar returns one account's stored image and when it last changed.
func (s *Store) Avatar(ctx context.Context, userID int64) ([]byte, int64, error) {
	var content []byte
	var updatedAt int64
	err := s.db.QueryRowContext(ctx, "SELECT content, updated_at FROM user_avatars WHERE user_id = ?", userID).Scan(&content, &updatedAt)
	return content, updatedAt, err
}

// HasAvatar reports whether an account has set an avatar.
func (s *Store) HasAvatar(ctx context.Context, userID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM user_avatars WHERE user_id = ?)", userID).Scan(&exists)
	return exists, err
}

// avatar serves a member's picture. It follows the same audience gate as the
// board, so a Private or Personal instance does not hand avatars to visitors.
func (a *App) avatar(w http.ResponseWriter, r *http.Request) {
	content, _, err := a.store.Avatar(r.Context(), pathID(r))
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("load avatar", "user", r.PathValue("id"), "error", err)
		http.Error(w, "could not load the avatar", http.StatusInternalServerError)
		return
	}
	kind := "image/png"
	if r.URL.Query().Get("still") != "1" && state(r).User != nil {
		animate, preferenceErr := a.store.AnimateAvatars(r.Context(), state(r).User.ID)
		if preferenceErr != nil {
			a.serverError(w, r, preferenceErr)
			return
		}
		if animate {
			animation, animationErr := a.store.AvatarAnimation(r.Context(), pathID(r))
			if animationErr != nil {
				a.serverError(w, r, animationErr)
				return
			}
			if len(animation) > 0 {
				content, kind = animation, "image/gif"
			}
		}
	}
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(content))
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(content)
	}
}

// saveAvatar handles the member's own upload or removal, and the animation
// preference that shares its form. Nothing is saved unless every part is valid.
func (a *App) saveAvatar(w http.ResponseWriter, r *http.Request) {
	user := *state(r).User
	if r.PostForm.Get("remove") == "1" {
		if r.MultipartForm != nil && len(r.MultipartForm.File) > 0 {
			a.render(w, r, 422, a.accountPage(r, "Choose either an upload or removal.", "", user.Email))
			return
		}
		if err := a.store.DeleteAvatar(r.Context(), user.ID); err != nil {
			a.serverError(w, r, err)
			return
		}
		a.redirect(w, r, "/account?saved=avatar")
		return
	}
	withPreference := r.PostForm.Get("preference") == "1"
	animate, ok := animationChoice(r.PostForm["animate"])
	if withPreference && !ok {
		a.render(w, r, 422, a.accountPage(r, "Choose a valid animation preference.", "", user.Email))
		return
	}
	data, err := uploadedImage(r, "avatar")
	if err != nil {
		a.render(w, r, http.StatusUnprocessableEntity, a.accountPage(r, avatarProblem(err), "", user.Email))
		return
	}
	if len(data) == 0 && !withPreference {
		a.render(w, r, http.StatusUnprocessableEntity, a.accountPage(r, "Choose an image to use as your avatar.", "", user.Email))
		return
	}
	saved := "avatar-settings"
	if len(data) > 0 {
		if err := a.store.SaveAvatar(r.Context(), user.ID, data); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				a.storeError(w, r, err)
				return
			}
			a.render(w, r, http.StatusUnprocessableEntity, a.accountPage(r, avatarProblem(err), "", user.Email))
			return
		}
		saved = "avatar"
	}
	if withPreference {
		if err := a.store.SetAnimateAvatars(r.Context(), user.ID, animate); err != nil {
			a.serverError(w, r, err)
			return
		}
	}
	a.redirect(w, r, "/account?saved="+saved+"#profile-avatar")
}

// animationChoice reads the "Show animated avatars" checkbox: absent means
// off, a single "1" means on, and anything else is not a choice.
func animationChoice(values []string) (animate, ok bool) {
	if len(values) > 1 || (len(values) == 1 && values[0] != "1") {
		return false, false
	}
	return len(values) == 1, true
}

// Avatar limits are stated when a picture breaks them, so the form itself
// can stay short.
var (
	errAvatarTooLarge  = userError("Choose a picture no larger than " + ui.Size(maxAvatarInputBytes) + ".")
	errAvatarTooBig    = userError("Choose a picture of at most 4 megapixels, such as 2048 by 2048 pixels.")
	errAvatarFormat    = userError("Choose a PNG, JPEG, or GIF picture.")
	errAvatarAnimation = userError("Choose a GIF that opens properly, up to 512 by 512 pixels and 64 frames.")
)

// avatarProblem turns a failed avatar save into a sentence for the member.
func avatarProblem(err error) string {
	var problem userError
	if errors.As(err, &problem) {
		return string(problem)
	}
	if errors.Is(err, errBrandImageTooLarge) {
		return string(errAvatarTooLarge)
	}
	return string(errAvatarFormat)
}

// avatarLibrary lists the member's imvault images to import as an avatar.
func (a *App) avatarLibrary(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		a.fail(w, r, 503, "Image integration is not configured. Ask the owner to connect an Imvault server.")
		return
	}
	token, err := a.imageToken(r.Context(), state(r).User.ID)
	if err != nil {
		a.redirect(w, r, "/account/imvault")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if len(query) > 100 || offset < 0 || offset > 100000 || offset%12 != 0 {
		a.fail(w, r, 400, "That library search is not valid.")
		return
	}
	files, more, err := a.vault.List(r.Context(), token, query, offset)
	p := Page{View: "avatar-library", Title: "Choose an avatar", Library: files, LibraryMore: more, LibraryLoaded: true, LibraryOffset: offset, Query: query, ImageServer: a.vault.Base}
	if err != nil {
		p.ImageError = vaultProblem(err)
	}
	a.render(w, r, 200, p)
}

// importAvatar copies one chosen imvault image into the local avatar store. The
// copy is deliberate: the avatar keeps working if imvault is unreachable later,
// and the original stays where it belongs.
func (a *App) importAvatar(w http.ResponseWriter, r *http.Request) {
	if a.vault == nil {
		a.fail(w, r, 503, "Image integration is not configured.")
		return
	}
	id := strings.TrimSpace(r.PostForm.Get("image_id"))
	if !imvault.IDPattern.MatchString(id) {
		a.fail(w, r, 400, "Choose an image from your Imvault library.")
		return
	}
	token, err := a.imageToken(r.Context(), state(r).User.ID)
	if err != nil {
		a.redirect(w, r, "/account/imvault")
		return
	}
	file, err := a.vault.File(r.Context(), token, id)
	if problem, ok := imvault.ScopeProblem(err); ok {
		a.fail(w, r, 403, problem)
		return
	}
	if err != nil {
		a.fail(w, r, 422, "That image is not in your Imvault library.")
		return
	}
	data, _, err := a.vault.Image(r.Context(), token, file.ID, file.Rendition())
	if problem, ok := imvault.ScopeProblem(err); ok {
		a.fail(w, r, 403, problem)
		return
	}
	if err != nil {
		a.fail(w, r, 502, "That image could not be fetched from Imvault right now.")
		return
	}
	if err := a.store.SaveAvatar(r.Context(), state(r).User.ID, data); err != nil {
		a.fail(w, r, 422, "That image could not be used as an avatar.")
		return
	}
	a.redirect(w, r, "/account?saved=avatar")
}

// removeMemberAvatar lets an owner clear an avatar for moderation.
func (a *App) removeMemberAvatar(w http.ResponseWriter, r *http.Request) {
	if err := a.store.RemoveMemberAvatar(r.Context(), state(r).User.ID, pathID(r)); err != nil {
		a.storeError(w, r, err)
		return
	}
	a.redirect(w, r, "/members?saved=avatar-removed")
}

// Animation preferences belong to the viewer and survive removing an avatar.
func (s *Store) AnimateAvatars(ctx context.Context, userID int64) (bool, error) {
	animate := true
	err := s.db.QueryRowContext(ctx, "SELECT animate FROM avatar_preferences WHERE user_id=?", userID).Scan(&animate)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return animate, err
}

func (s *Store) SetAnimateAvatars(ctx context.Context, userID int64, animate bool) error {
	result, err := s.db.ExecContext(ctx, "INSERT INTO avatar_preferences(user_id,animate) SELECT id,? FROM users WHERE id=? AND deleted=0 AND suspended=0 AND join_nonce IS NULL ON CONFLICT(user_id) DO UPDATE SET animate=excluded.animate", animate, userID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) AvatarAnimation(ctx context.Context, userID int64) ([]byte, error) {
	var animation []byte
	err := s.db.QueryRowContext(ctx, "SELECT animation FROM user_avatars WHERE user_id=?", userID).Scan(&animation)
	return animation, err
}

func (a *App) saveAvatarPreference(w http.ResponseWriter, r *http.Request) {
	animate, ok := animationChoice(r.PostForm["animate"])
	if !ok {
		a.render(w, r, 422, a.accountPage(r, "Choose a valid animation preference.", "", state(r).User.Email))
		return
	}
	if err := a.store.SetAnimateAvatars(r.Context(), state(r).User.ID, animate); err != nil {
		a.serverError(w, r, err)
		return
	}
	a.redirect(w, r, "/account?saved=animation#profile-avatar")
}
