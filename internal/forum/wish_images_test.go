//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"bytes"
	"context"
	"database/sql"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestWishAttachmentPreviewHonorsImageRoutePermissions(t *testing.T) {
	t.Parallel()
	app, _, owner, upstream := imageTestApp(t)
	ctx := t.Context()
	upstream.imageBytes = pngAvatarFixture(t, 48, 36)
	app.config.BaseURL = "https://forum.example"
	reader := &User{ID: testMember(t, app.store, "reader"), Role: "member"}
	outsider := &User{ID: testMember(t, app.store, "outside"), Role: "member"}
	board, err := app.store.SaveBoard(ctx, owner, Board{Name: "Friends' photos", Category: "Personal", Restricted: true}, map[int64]string{reader.ID: "read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	topic, err := app.store.CreateTopic(ctx, board, owner, "Lake photos", "From last weekend", AudienceMembers, Attachment{
		Server: app.vault.Base, RemoteID: "own", CredentialUserID: sql.NullInt64{Int64: owner, Valid: true},
		Name: "Lake\x1b]52;c;secret\a photo.png", Rendition: "preview",
	})
	if err != nil {
		t.Fatal(err)
	}
	var img, post int64
	if err := app.store.db.QueryRow("SELECT id, post_id FROM attachments").Scan(&img, &post); err != nil {
		t.Fatal(err)
	}
	m := wishFor(t, app, "reader", board, topic)
	m.profile = colorprofile.TrueColor
	previous := upstream.requests
	result := m.load()().(wishResult)
	model, _ := m.Update(result)
	if result.err != nil || len(result.posts) != 1 || len(result.posts[0].Images) != 1 || upstream.requests != previous {
		t.Fatal("attachment names should load without contacting Imvault")
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: 'i', Text: "i"})
	m = model.(wishModel)
	if text := m.View().Content; !strings.Contains(text, "Lake photo.png") || strings.Contains(text, "secret") {
		t.Fatalf("unsafe or missing caption: %q", text)
	}
	model, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	preview := cmd().(wishImageResult)
	model, _ = model.Update(preview)
	m = model.(wishModel)
	if preview.image == nil || !strings.Contains(m.View().Content, "\x1b[38;2;") || !strings.Contains(m.View().Content, "https://forum.example/images/1") {
		t.Fatalf("terminal did not render the protected image: %+v", preview)
	}
	m.profile = colorprofile.ASCII
	if text := m.View().Content; !strings.Contains(text, "Open in your browser") || strings.Contains(text, "\x1b[38;2;") {
		t.Fatalf("the fallback did not replace the color preview: %q", text)
	}

	remote := app.vault.HTTP.Transport
	app.vault.HTTP.Transport = vaultTransport(func(r *http.Request) (*http.Response, error) {
		response, err := remote.RoundTrip(r)
		if r.URL.Path == "/f/own/thumb" {
			if _, removeErr := app.store.RemovePost(ctx, owner, post, 0, false); removeErr != nil {
				t.Fatal(removeErr)
			}
		}
		return response, err
	})

	allowed := sessionClient(t, app, reader)
	requireStatus(t, allowed.request("GET", "/images/1", nil, nil), 200)
	denied := sessionClient(t, app, outsider)
	before := upstream.requests
	requireStatus(t, denied.request("GET", "/images/1", nil, nil), 404)
	outside := wishFor(t, app, "outside", board, topic)
	outside.profile = colorprofile.TrueColor
	view := outside.loadImage(context.Background(), func() {}, img)().(wishImageResult)
	if view.path != "" || view.image != nil || upstream.requests != before {
		t.Fatal("an outsider reached Imvault or received a protected attachment")
	}

	m.profile = colorprofile.TrueColor
	removed := m.loadImage(context.Background(), func() {}, img)().(wishImageResult)
	if removed.path != "" || removed.image != nil {
		t.Fatal("preview survived removal during the upstream request")
	}
	model, _ = m.Update(wishCheck{})
	if text := model.View().Content; !strings.Contains(text, "This attachment is unavailable") || strings.Contains(text, "Lake photo.png") {
		t.Fatalf("open preview survived removal: %q", text)
	}
	requireStatus(t, allowed.request("GET", "/images/1", nil, nil), 404)
	if refreshed := m.load()().(wishResult); refreshed.err != nil || len(refreshed.posts) != 1 || len(refreshed.posts[0].Images) != 0 {
		t.Fatalf("removed attachment still listed: %+v", refreshed)
	}
}

func TestWishAttachmentPreviewBounds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data []byte
	}{
		{"malformed", []byte("invalid")},
		{"oversized bytes", make([]byte, wishImageBytes+1)},
		{"oversized dimensions", grayPNG(t, 2048, 1024)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if m, err := readWishImage(bytes.NewReader(test.data)); m != nil || err == nil {
				t.Fatal("invalid image accepted")
			}
		})
	}
	img, err := readWishImage(bytes.NewReader(pngAvatarFixture(t, 71, 13)))
	if err != nil {
		t.Fatal(err)
	}
	for cols := 1; cols <= 64; cols++ {
		for _, rows := range []int{1, 3, 8} {
			preview := wishMosaic(img, cols, rows)
			if len(preview) < 1 || len(preview) > rows {
				t.Fatalf("preview has %d rows within a %d-row budget", len(preview), rows)
			}
			for _, line := range preview {
				if width := ansi.StringWidth(line); width < 1 || width > cols {
					t.Fatalf("preview uses %d columns within a %d-column budget", width, cols)
				}
			}
		}
	}
}

func FuzzWishImageDecode(f *testing.F) {
	f.Add([]byte("invalid"))
	f.Add(testPNG)
	var seed bytes.Buffer
	if err := png.Encode(&seed, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		f.Fatal(err)
	}
	f.Add(seed.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		img, err := readWishImage(bytes.NewReader(data))
		if err != nil {
			return
		}
		if bounds := img.Bounds(); bounds.Dx() < 1 || bounds.Dy() < 1 || bounds.Dx() > wishImagePixels/bounds.Dy() {
			t.Fatalf("invalid dimensions survived decode: %v", bounds)
		}
	})
}
