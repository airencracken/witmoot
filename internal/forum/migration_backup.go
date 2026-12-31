package forum

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/airencracken/comfylib/autobackup"
)

var migrationFiles = []string{"001_initial.sql", "002_access_modes.sql", "003_imvault.sql", "004_invitations.sql", "005_board_access_and_edits.sql", "006_board_lifecycle.sql", "007_user_groups.sql", "008_invite_attribution.sql", "009_instance_branding.sql", "010_auth_tokens.sql", "011_user_email.sql", "012_user_avatars.sql", "013_community_care.sql", "014_moderation_log.sql", "015_account_deletion.sql", "016_display_timezone.sql", "017_version_display.sql", "018_avatar_animation.sql", "019_member_profiles.sql", "020_recent_posts.sql", "021_forget_activity.sql", "022_site_palette.sql", "023_two_factor.sql", "024_bookmarks.sql", "025_reading_progress.sql", "026_polls.sql", "027_thread_notes.sql", "028_poll_choices_and_events.sql", "029_topic_post_counts.sql", "030_mentions.sql", "031_drafts.sql", "032_digests.sql", "033_email_confirmation.sql", "034_api_keys.sql", "035_join_requests.sql", "036_api_key_terms.sql"}

// OpenInstance opens an instance people use. An older database is backed up
// before anything in it changes; u says which version runs, how to go ahead
// without a backup and where to log.
func OpenInstance(ctx context.Context, path string, u autobackup.Upgrade) (*Store, error) {
	return openStore(path, func(s *Store, database string) error {
		dataDir := filepath.Dir(database)
		u.App, u.Directory = "witmoot", filepath.Join(dataDir, "backups")
		u.Pending = s.pendingUpgrade
		u.Snapshot = func(ctx context.Context, destination string, limit int64) error {
			return s.upgradeSnapshot(ctx, dataDir, destination, limit)
		}
		return u.Run(ctx, func(context.Context) error { return s.migrate() })
	})
}

// pendingUpgrade names the schema of an older database. One without accounts
// has nothing in it to lose.
func (s *Store) pendingUpgrade(ctx context.Context) (string, error) {
	var version, users int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return "", err
	}
	if version == 0 || version >= len(migrationFiles) {
		return "", nil
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil || users == 0 {
		return "", err
	}
	return strconv.Itoa(version), nil
}

// upgradeSnapshot copies the database as an older version left it, with the
// Imvault connection key. A lost or damaged key fails a daily backup, but an
// upgrade doesn't make that any worse, so here it is only logged.
func (s *Store) upgradeSnapshot(ctx context.Context, dataDir, destination string, limit int64) error {
	if err := s.snapshotDatabase(ctx, destination, limit); err != nil {
		return err
	}
	key := filepath.Join(dataDir, "imvault.key")
	info, err := os.Lstat(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 {
		slog.Warn("the backup before the upgrade leaves out imvault.key, which is not a regular 32-byte file")
		return nil
	}
	return autobackup.CopyPrivate(ctx, key, filepath.Join(destination, "imvault.key"), 32)
}
