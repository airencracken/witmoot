// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"log/slog"
	"time"
)

// backgroundInterval is how often the server tidies up in the background.
const backgroundInterval = time.Hour

// RunBackground does periodic housekeeping until ctx ends: it removes
// expired drafts and drafts whose author lost access.
func (a *App) RunBackground(ctx context.Context) {
	ticker := time.NewTicker(backgroundInterval)
	defer ticker.Stop()
	for {
		a.backgroundOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) backgroundOnce(ctx context.Context) {
	if err := a.store.SweepDrafts(ctx); err != nil && ctx.Err() == nil {
		slog.Error("sweep drafts", "error", err)
	}
}
