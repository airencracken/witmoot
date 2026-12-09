// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"errors"
	"time"
)

// scheduleHorizon is how far ahead a poll closing time or an event may be set.
const scheduleHorizon = 2 * 366 * 24 * time.Hour

var errLocalTime = errors.New("invalid local time")

// parseLocalTime reads a datetime-local form value as a wall-clock time in
// the member's display timezone and returns it as a Unix time. The result
// must lie after now and within the scheduling horizon. A wall-clock time
// skipped by a daylight saving change moves forward, as time.Date does.
func parseLocalTime(value string, location *time.Location, now time.Time) (int64, error) {
	if location == nil {
		location = time.UTC
	}
	if len(value) > len("2006-01-02T15:04:05") {
		return 0, errLocalTime
	}
	var at time.Time
	var err error
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if at, err = time.ParseInLocation(layout, value, location); err == nil {
			break
		}
	}
	if err != nil {
		return 0, errLocalTime
	}
	if !at.After(now) || at.After(now.Add(scheduleHorizon)) {
		return 0, errLocalTime
	}
	return at.Unix(), nil
}
