//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/mosaic"
	_ "golang.org/x/image/webp"
)

const (
	wishImageBytes  = 1 << 20
	wishImagePixels = 1 << 20
)

type wishImagePanel struct {
	index   int
	id      int64
	cancel  context.CancelFunc
	loading bool
	result  wishImageResult
}

type wishImageResult struct {
	generation uint64
	name, path string
	image      image.Image
	revoked    bool
}

type wishAttachment struct {
	Attachment
	postNumber int
}

func (m wishModel) attachments() []wishAttachment {
	var attachments []wishAttachment
	for _, post := range m.posts {
		if post.Removed {
			continue
		}
		for _, img := range post.Images {
			attachments = append(attachments, wishAttachment{img, post.Number})
		}
	}
	return attachments
}

func (m wishModel) updateImagePanel(key string) (tea.Model, tea.Cmd) {
	panel := m.images
	if panel.id != 0 {
		if key == "esc" || key == "left" {
			if panel.cancel != nil {
				panel.cancel()
			}
			m.generation++
			m.images = &wishImagePanel{index: panel.index}
		}
		return m, nil
	}
	attachments := m.attachments()
	switch key {
	case "esc", "left":
		m.images = nil
	case "j", "down":
		panel.index = min(panel.index+1, max(0, len(attachments)-1))
	case "k", "up":
		panel.index = max(0, panel.index-1)
	case "enter", "right":
		if len(attachments) == 0 {
			return m, nil
		}
		m.generation++
		panel.id = attachments[panel.index].ID
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		panel.cancel, panel.loading = cancel, true
		return m, m.loadImage(ctx, cancel, panel.id)
	}
	return m, nil
}

func (m wishModel) loadImage(ctx context.Context, cancel context.CancelFunc, id int64) tea.Cmd {
	return func() tea.Msg {
		defer cancel()
		result := wishImageResult{generation: m.generation}
		user, err := m.account()
		if err != nil {
			result.revoked = true
			return result
		}
		attachment, token, err := m.app.attachmentSource(ctx, id, &user)
		if err != nil {
			return result
		}
		result.name = wishText(attachment.Name, false)
		result.path = strings.TrimRight(m.app.config.BaseURL, "/") + fmt.Sprintf("/images/%d", id)
		if m.profile >= colorprofile.ANSI {
			body, _, err := m.app.vault.StreamImage(ctx, token, attachment.RemoteID, "thumb")
			if err == nil {
				defer body.Close()
				result.image, _ = readWishImage(body)
			}
		}
		// The attachment may have been removed while Imvault responded.
		current, err := m.account()
		if err != nil {
			return wishImageResult{generation: m.generation, revoked: true}
		}
		check, stop := context.WithTimeout(m.ctx, time.Second)
		defer stop()
		if _, err := m.app.store.Attachment(check, id, &current); err != nil {
			return wishImageResult{generation: m.generation}
		}
		return result
	}
}

func readWishImage(body io.Reader) (image.Image, error) {
	data, err := io.ReadAll(io.LimitReader(body, wishImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > wishImageBytes {
		return nil, errors.New("image preview exceeds byte limit")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > wishImagePixels/cfg.Height {
		return nil, errors.New("image preview exceeds pixel limit")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

func (m wishModel) imageView(width, height int) tea.View {
	panel := m.images
	if panel.id == 0 {
		var lines []string
		attachments := m.attachments()
		start := max(0, panel.index-max(1, height-2)+1)
		for i, img := range attachments[start:] {
			label := fmt.Sprintf("#%d  %s", img.postNumber, wishText(img.Name, false))
			lines = append(lines, wishSelection(start+i == panel.index, label))
		}
		return wishView("Witmoot  /  Attachments", "Enter: preview  Esc: thread", lines, width, height)
	}
	title := "Witmoot  /  Attachment"
	help := "Esc: attachments"
	result := panel.result
	switch {
	case panel.loading:
		return wishView(title, help, []string{"Loading..."}, width, height)
	case result.path == "":
		return wishView(title, help, []string{"This attachment is unavailable."}, width, height)
	}

	title += "  /  " + result.name
	link := strings.Split(ansi.Hardwrap(wishText(result.path, false), width, true), "\n")
	if m.profile < colorprofile.ANSI || result.image == nil || width < 12 || height-2-len(link) < 3 {
		lines := append([]string{"Open in your browser"}, link...)
		if len(lines) > height-2 {
			lines = link
		}
		return wishView(title, help, lines, width, height)
	}
	output := wishMosaic(result.image, min(width, 72), min(height-2-len(link), 24))
	return wishView(title, help, append(link, output...), width, height)
}

func wishMosaic(img image.Image, cols, rows int) []string {
	bounds := img.Bounds()
	cols = min(cols, max(1, rows*2*bounds.Dx()/bounds.Dy()))
	rows = min(rows, max(1, cols*bounds.Dy()/(2*bounds.Dx())))
	// Mosaic renders one cell per 2x2 pixel block.
	rendered := mosaic.Render(img, 2*cols, 2*rows)
	return strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
}
