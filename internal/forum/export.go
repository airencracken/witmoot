package forum

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/airencracken/comfylib/memberprofile"
)

// exportFormat and exportVersion identify the archive so an importer, or a
// person reading it in five years, knows what they are holding.
const (
	exportFormat  = "witmoot-account-export"
	exportVersion = 1
)

// The export is built from purpose-written types rather than the store structs.
// Serialising a User would put the password hash in a file the account can
// download, which is exactly the mistake worth designing against.

type exportManifest struct {
	Format     string             `json:"format"`
	Version    int                `json:"version"`
	ExportedAt string             `json:"exported_at"`
	Site       exportSite         `json:"site"`
	Account    exportAccount      `json:"account"`
	Boards     []exportBoard      `json:"boards"`
	Topics     []exportTopic      `json:"topics"`
	Posts      []exportPost       `json:"posts"`
	Polls      []exportPoll       `json:"polls,omitempty"`
	Events     []exportEvent      `json:"events,omitempty"`
	Notes      []exportThreadNote `json:"thread_notes,omitempty"`
	Drafts     []exportDraft      `json:"drafts,omitempty"`
	Note       string             `json:"note"`
	Members    []exportMember     `json:"members,omitempty"`
	Policy     *CommunityPolicy   `json:"policy,omitempty"`
}

type exportSite struct {
	Name      string `json:"name"`
	SourceURL string `json:"source_url,omitempty"`
}

type exportAccount struct {
	Profile           *memberprofile.Profile `json:"profile,omitempty"`
	Timezone          string                 `json:"timezone"`
	Username          string                 `json:"username"`
	Role              string                 `json:"role"`
	CreatedAt         string                 `json:"created_at"`
	Email             string                 `json:"email,omitempty"`
	HasAvatar         bool                   `json:"has_avatar"`
	AnimateAvatars    *bool                  `json:"animate_avatars,omitempty"`
	HasAnimatedAvatar bool                   `json:"has_animated_avatar,omitempty"`
}

type exportBoard struct {
	ID       int64  `json:"id"`
	Category string `json:"category"`
	Name     string `json:"name"`
}

type exportTopic struct {
	ID        int64  `json:"id"`
	BoardID   int64  `json:"board_id"`
	Title     string `json:"title"`
	Audience  string `json:"audience"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	Posts     int    `json:"post_count"`
	URL       string `json:"url"`
}

type exportPost struct {
	ID          int64              `json:"id"`
	TopicID     int64              `json:"topic_id"`
	BoardID     int64              `json:"board_id"`
	TopicTitle  string             `json:"topic_title"`
	BoardName   string             `json:"board_name"`
	Number      int64              `json:"number"`
	Body        string             `json:"body"`
	Author      string             `json:"author"`
	AuthorID    int64              `json:"author_id"`
	CreatedAt   string             `json:"created_at"`
	EditedAt    string             `json:"edited_at,omitempty"`
	Revision    int64              `json:"revision"`
	URL         string             `json:"url"`
	Attachments []exportAttachment `json:"attachments,omitempty"`
	Removed     bool               `json:"removed,omitempty"`
}

// exportPoll records a poll. Choice positions start at 1. Votes are the
// member's own in a member archive and everyone's in a community archive.
type exportPoll struct {
	TopicID    int64              `json:"topic_id"`
	TopicTitle string             `json:"topic_title,omitempty"`
	Question   string             `json:"question,omitempty"`
	Multiple   bool               `json:"multiple_choice"`
	Closed     bool               `json:"closed_early"`
	ClosesAt   string             `json:"closes_at,omitempty"`
	Choices    []exportPollChoice `json:"choices,omitempty"`
	Votes      []exportVote       `json:"votes"`
}

type exportPollChoice struct {
	Position int    `json:"position"`
	Label    string `json:"label"`
	Votes    int    `json:"votes"`
}

type exportVote struct {
	MemberID int64  `json:"member_id"`
	Member   string `json:"member"`
	Choice   int    `json:"choice"`
}

// exportEvent records a "who's coming" event and its answers.
type exportEvent struct {
	TopicID    int64            `json:"topic_id"`
	TopicTitle string           `json:"topic_title,omitempty"`
	StartsAt   string           `json:"starts_at,omitempty"`
	Place      string           `json:"place,omitempty"`
	RespondBy  string           `json:"respond_by,omitempty"`
	Responses  []exportResponse `json:"responses"`
}

// exportThreadNote is a conversation's thread note, with the IDs of the posts it
// points to. Only the community archive carries notes: a note has no single
// author, so a member archive cannot claim it as theirs.
type exportThreadNote struct {
	TopicID  int64   `json:"topic_id"`
	Body     string  `json:"body"`
	PostIDs  []int64 `json:"post_ids"`
	Revision int64   `json:"revision"`
}

type exportResponse struct {
	MemberID int64  `json:"member_id"`
	Member   string `json:"member"`
	Answer   string `json:"answer"`
	Guests   int    `json:"guests"`
}

type exportAttachment struct {
	Name      string `json:"name"`
	Rendition string `json:"rendition"`
	Server    string `json:"server"`
	RemoteID  string `json:"remote_id"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Note      string `json:"note,omitempty"`
	ID        int64  `json:"-"`
}

// exportView is what the offline archive page renders.
type exportView struct {
	timezone *time.Location
	Manifest exportManifest
}

const exportNote = "Your own posts only; other people's replies are not included. " +
	"Available shared previews are included, with links to their Imvault pages. " +
	"Fetch your originals from your Imvault account export. " +
	"Removed posts appear as placeholders, without their former text or image references. " +
	"Boards and conversations you can no longer read are listed without their names. " +
	"Polls and events you started or answered are included with your own votes and answers only. " +
	"Your unsent drafts are included, with the conversation or board each belongs to. " +
	"Passwords, sessions, and image connections are never included."

// Exports are prepared in a private temporary file before successful headers.
// Only one archive is prepared or downloaded at a time.
func (a *App) handleAccountExport(w http.ResponseWriter, r *http.Request) {
	a.handleExport(w, r, false)
}

func (a *App) handleCommunityExport(w http.ResponseWriter, r *http.Request) {
	a.handleExport(w, r, true)
}

func (a *App) handleExport(w http.ResponseWriter, r *http.Request, community bool) {
	select {
	case a.exportSlots <- struct{}{}:
		defer func() { <-a.exportSlots }()
	default:
		w.Header().Set("Retry-After", "10")
		http.Error(w, "Another export is being prepared. Try again shortly.", 503)
		return
	}
	user := state(r).User
	ctx := r.Context()

	var contributions Contributions
	var err error
	if community {
		contributions, err = a.store.CommunityContributions(ctx, user)
	} else {
		contributions, err = a.store.MemberContributions(ctx, user)
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	avatar, _, avatarErr := a.store.Avatar(ctx, user.ID)
	if avatarErr != nil && !errors.Is(avatarErr, sql.ErrNoRows) {
		a.serverError(w, r, avatarErr)
		return
	}

	var biography *memberprofile.Profile
	var drafts []exportDraft
	if !community {
		if drafts, err = a.store.memberDrafts(ctx, user); err != nil {
			a.serverError(w, r, err)
			return
		}
		profile, err := a.store.MemberProfile(ctx, user.ID)
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		biography = &profile.Biography
	}
	origin := a.origin(r)
	manifest := exportManifest{
		Format:     exportFormat,
		Version:    exportVersion,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Site:       exportSite{Name: a.siteName(r), SourceURL: a.config.SourceURL},
		Account: exportAccount{
			Profile:   biography,
			Timezone:  displayTimezone(user.Timezone).String(),
			Username:  user.Username,
			Role:      user.Role,
			CreatedAt: time.Unix(user.CreatedAt, 0).UTC().Format(time.RFC3339),
			Email:     user.Email,
			HasAvatar: len(avatar) > 0,
		},
		Note:   exportNote,
		Drafts: drafts,
	}
	if community {
		manifest.Format = "witmoot-community-export"
		manifest.Policy = contributions.Policy
		manifest.Note = "Every board and conversation, including private ones, with every poll vote and event answer. Available shared previews are included; unavailable previews retain Imvault links. Passwords, sessions, account email addresses and image credentials are omitted."
		manifest.Account.Email = ""
		manifest.Members = contributions.Members
	}
	for _, b := range contributions.Boards {
		manifest.Boards = append(manifest.Boards, exportBoard(b))
	}
	for _, t := range contributions.Topics {
		manifest.Topics = append(manifest.Topics, exportTopic{
			ID: t.ID, BoardID: t.BoardID, Title: t.Title, Audience: t.Audience,
			CreatedAt: time.Unix(t.CreatedAt, 0).UTC().Format(time.RFC3339),
			UpdatedAt: time.Unix(t.UpdatedAt, 0).UTC().Format(time.RFC3339),
			Posts:     t.Posts,
			URL:       fmt.Sprintf("%s/topics/%d", origin, t.ID),
		})
	}
	for _, p := range contributions.Posts {
		post := exportPost{
			ID: p.ID, TopicID: p.TopicID, BoardID: p.BoardID,
			TopicTitle: p.TopicTitle, BoardName: p.BoardName, Number: p.Number,
			Body:      postBody(p.Body, p.Removed, p.Author),
			Author:    p.Author,
			AuthorID:  p.AuthorID,
			CreatedAt: time.Unix(p.CreatedAt, 0).UTC().Format(time.RFC3339),
			Revision:  p.Revision,
			Removed:   p.Removed,
			URL:       fmt.Sprintf("%s/topics/%d?page=%d#post-%d", origin, p.TopicID, (p.Number-1)/int64(pageSize)+1, p.ID),
		}
		if p.EditedAt > 0 {
			post.EditedAt = time.Unix(p.EditedAt, 0).UTC().Format(time.RFC3339)
		}
		for _, attachment := range p.Attachments {
			post.Attachments = append(post.Attachments, exportAttachment{Name: attachment.Name, Rendition: attachment.Rendition, Server: attachment.Server, RemoteID: attachment.RemoteID, ID: attachment.ID, URL: attachment.Server + "/f/" + attachment.RemoteID})
		}
		manifest.Posts = append(manifest.Posts, post)
	}

	manifest.Polls, manifest.Events = exportExtras(contributions)
	for _, n := range contributions.Notes {
		manifest.Notes = append(manifest.Notes, exportThreadNote(n))
	}

	temp, err := os.CreateTemp("", "witmoot-export-*.zip")
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := a.writeExport(zip.NewWriter(temp), manifest, avatar, exportOptions{ctx, user}); err != nil {
		a.serverError(w, r, err)
		return
	}
	info, err := temp.Stat()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	filename := exportFilename(user.Username)
	if community {
		filename = exportFilename("community")
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if r.Method == http.MethodHead {
		return
	}
	if _, err := temp.Seek(0, io.SeekStart); err != nil {
		a.serverError(w, r, err)
		return
	}
	if n, err := io.Copy(w, temp); err != nil || n != info.Size() {
		panic(http.ErrAbortHandler)
	}
	slog.Info("data exported", "user", user.ID, "community", community, "posts", len(manifest.Posts))
}

type exportMember struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}
type exportOptions struct {
	ctx  context.Context
	user *User
}

// writeExport writes every archive entry and then the zip directory. Close is
// part of the archive, so its error is as fatal as any other.
func (a *App) writeExport(archive *zip.Writer, manifest exportManifest, avatar []byte, options ...exportOptions) error {
	if len(options) > 0 {
		if err := a.exportImages(archive, &manifest, options[0]); err != nil {
			return err
		}
	}
	if len(options) > 0 && len(avatar) > 0 {
		animation, err := a.store.AvatarAnimation(options[0].ctx, options[0].user.ID)
		if err != nil {
			return err
		}
		if len(animation) > 0 {
			entry, err := archive.Create("avatar.gif")
			if err != nil {
				return err
			}
			if _, err := entry.Write(animation); err != nil {
				return err
			}
			manifest.Account.HasAnimatedAvatar = true
		}
	}
	if len(options) > 0 && manifest.Format != "witmoot-community-export" {
		animate, err := a.store.AnimateAvatars(options[0].ctx, options[0].user.ID)
		if err != nil {
			return err
		}
		manifest.Account.AnimateAvatars = &animate
	}
	if err := writeJSONEntry(archive, "manifest.json", manifest); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := a.writeArchivePage(archive, manifest); err != nil {
		return fmt.Errorf("write archive page: %w", err)
	}
	if len(avatar) > 0 {
		entry, err := archive.Create("avatar.png")
		if err != nil {
			return fmt.Errorf("write avatar: %w", err)
		}
		if _, err := entry.Write(avatar); err != nil {
			return fmt.Errorf("write avatar: %w", err)
		}
	}
	return archive.Close()
}

// Stamp uses the saved display timezone in the readable offline archive;
// machine timestamps in the manifest remain UTC.
func (v exportView) Stamp(value string) string {
	if instant, err := time.Parse(time.RFC3339, value); err == nil {
		return (Page{timezone: v.timezone}).Stamp(instant.Unix())
	}
	return value
}

// Past reports whether a manifest time had passed when the archive was made,
// so a poll that closed on time reads as closed, as it does on the site.
func (v exportView) Past(value string) bool {
	at, err := time.Parse(time.RFC3339, value)
	exported, exportErr := time.Parse(time.RFC3339, v.Manifest.ExportedAt)
	return err == nil && exportErr == nil && !at.After(exported)
}

// Note returns the thread note for a conversation, if the archive has one.
func (v exportView) Note(topicID int64) *exportThreadNote {
	for i := range v.Manifest.Notes {
		if v.Manifest.Notes[i].TopicID == topicID {
			return &v.Manifest.Notes[i]
		}
	}
	return nil
}

// PostNumber is a post's number in its conversation, or 0 when the archive
// does not hold it.
func (v exportView) PostNumber(id int64) int64 {
	for _, p := range v.Manifest.Posts {
		if p.ID == id {
			return p.Number
		}
	}
	return 0
}

// exportFilename is the name the browser saves the archive as.
func exportFilename(username string) string {
	return fmt.Sprintf("witmoot-%s-%s.zip", username, time.Now().UTC().Format("2006-01-02"))
}

// writeArchivePage adds the readable, offline view of the same material.
func (a *App) writeArchivePage(archive *zip.Writer, manifest exportManifest) error {
	entry, err := archive.Create("archive.html")
	if err != nil {
		return err
	}
	return a.templates.ExecuteTemplate(entry, "export", exportView{Manifest: manifest, timezone: displayTimezone(manifest.Account.Timezone)})
}

// writeJSONEntry adds a JSON document to the archive.
func writeJSONEntry(archive *zip.Writer, name string, payload any) error {
	entry, err := archive.Create(name)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(entry)
	encoder.SetIndent("", "  ")
	return encoder.Encode(payload)
}

func exportStamp(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

// exportExtras converts polls and events for the manifest. Vote counts cover
// the ballots in this archive, so a member archive counts only their own.
func exportExtras(c Contributions) ([]exportPoll, []exportEvent) {
	var polls []exportPoll
	for _, p := range c.Polls {
		poll := exportPoll{TopicID: p.TopicID, TopicTitle: p.TopicTitle, Question: p.Question, Multiple: p.Multiple, Closed: p.Closed, ClosesAt: exportStamp(p.ClosesAt), Votes: []exportVote{}}
		for i, label := range p.Choices {
			poll.Choices = append(poll.Choices, exportPollChoice{Position: i + 1, Label: label})
		}
		for _, v := range p.Votes {
			poll.Votes = append(poll.Votes, exportVote(v))
			if v.Choice >= 1 && v.Choice <= len(poll.Choices) {
				poll.Choices[v.Choice-1].Votes++
			}
		}
		polls = append(polls, poll)
	}
	var events []exportEvent
	for _, e := range c.Events {
		event := exportEvent{TopicID: e.TopicID, TopicTitle: e.TopicTitle, StartsAt: exportStamp(e.StartsAt), Place: e.Place, RespondBy: exportStamp(e.RespondBy), Responses: []exportResponse{}}
		for _, r := range e.Responses {
			event.Responses = append(event.Responses, exportResponse(r))
		}
		events = append(events, event)
	}
	return polls, events
}
