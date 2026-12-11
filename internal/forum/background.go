// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"log/slog"
	"time"
)

const (
	// backgroundInterval is how often the server checks for due digests.
	// Digests go out within this long of the hour a member picked.
	backgroundInterval = 5 * time.Minute
	// draftSweepInterval is how often expired and orphaned drafts are removed.
	draftSweepInterval = time.Hour
)

// RunBackground does periodic work until ctx ends: it sends weekly digests
// as they come due, removes expired drafts and drafts whose author lost
// access, and deletes requests to join that nobody answered in time.
func (a *App) RunBackground(ctx context.Context) {
	ticker := time.NewTicker(backgroundInterval)
	defer ticker.Stop()
	var swept time.Time
	for {
		if time.Since(swept) >= draftSweepInterval {
			swept = time.Now()
			if err := a.store.SweepDrafts(ctx); err != nil && ctx.Err() == nil {
				slog.Error("sweep drafts", "error", err)
			}
			if err := a.store.pruneEmailConfirmations(ctx, a.clock()); err != nil && ctx.Err() == nil {
				slog.Error("prune email confirmations", "error", err)
			}
			// Requests nobody answered in 30 days are deleted.
			if _, err := a.joinRequests.Expire(ctx); err != nil && ctx.Err() == nil {
				slog.Error("expire requests to join", "error", err)
			}
		}
		if err := a.SendDigests(ctx); err != nil && ctx.Err() == nil {
			slog.Error("send weekly digests", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
