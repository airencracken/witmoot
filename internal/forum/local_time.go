// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"time"

	"github.com/airencracken/comfylib/displaytime"
)

// scheduleHorizon is how far ahead a poll closing time or an event may be set.
const scheduleHorizon = 2 * 366 * 24 * time.Hour

// parseLocalTime reads a datetime-local form value as a wall-clock time in
// the member's display timezone and returns it as a Unix time. The result
// must lie after now and within the scheduling horizon. Daylight saving
// changes resolve as comfylib displaytime.ParseLocal documents: a skipped
// time moves forward by the gap, and a repeated time names its first
// occurrence, as calendar apps do.
func parseLocalTime(value string, location *time.Location, now time.Time) (int64, error) {
	at, err := displaytime.ParseFuture(value, location, now, scheduleHorizon)
	if err != nil {
		return 0, err
	}
	return at.Unix(), nil
}
