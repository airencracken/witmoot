package forum

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

var migrationFiles = []string{"001_initial.sql", "002_access_modes.sql", "003_imvault.sql", "004_invitations.sql", "005_board_access_and_edits.sql", "006_board_lifecycle.sql", "007_user_groups.sql", "008_invite_attribution.sql", "009_instance_branding.sql", "010_auth_tokens.sql", "011_user_email.sql", "012_user_avatars.sql", "013_community_care.sql", "014_moderation_log.sql", "015_account_deletion.sql", "016_display_timezone.sql", "017_version_display.sql", "018_avatar_animation.sql", "019_member_profiles.sql", "020_recent_posts.sql", "021_forget_activity.sql", "022_site_palette.sql", "023_two_factor.sql", "024_bookmarks.sql", "025_reading_progress.sql", "026_polls.sql", "027_thread_notes.sql", "028_poll_choices_and_events.sql", "029_topic_post_counts.sql", "030_mentions.sql", "031_drafts.sql", "032_digests.sql", "033_email_confirmation.sql", "034_api_keys.sql", "035_join_requests.sql", "036_api_key_terms.sql"}

func (s *Store) backupBeforeMigration(database string) (err error) {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 || version >= len(migrationFiles) {
		return nil
	}
	directory, err := os.MkdirTemp(filepath.Dir(database), fmt.Sprintf("witmoot-before-v%d-", version))
	if err != nil {
		return fmt.Errorf("create pre-migration backup: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, os.RemoveAll(directory))
		}
	}()
	snapshot := filepath.Join(directory, "witmoot.db")
	if _, err := s.db.Exec("VACUUM INTO ?", snapshot); err != nil {
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	if err := os.Chmod(snapshot, 0o600); err != nil {
		return err
	}
	file, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	err = errors.Join(file.Sync(), file.Close())
	if err != nil {
		return err
	}
	for _, path := range []string{directory, filepath.Dir(directory)} {
		dir, err := os.Open(path)
		if err != nil {
			return err
		}
		err = errors.Join(dir.Sync(), dir.Close())
		if err != nil {
			return err
		}
	}
	complete = true
	slog.Info("Pre-migration database backup saved", "path", snapshot, "schema", version)
	return nil
}
