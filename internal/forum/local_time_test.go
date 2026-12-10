// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"testing"
	"time"
)

func TestParseLocalTimeReadsWallClockInTheMembersZone(t *testing.T) {
	t.Parallel()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("timezone data unavailable")
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Time
		ok    bool
	}{
		{"2026-12-24T18:00", time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC), true},
		{"2027-07-01T18:00", time.Date(2027, 7, 1, 16, 0, 0, 0, time.UTC), true},
		// 02:30 does not exist on 28 March 2027 in Berlin; it moves forward
		// by the gap, to 03:30 summer time.
		{"2027-03-28T02:30", time.Date(2027, 3, 28, 1, 30, 0, 0, time.UTC), true},
		// 02:30 happens twice on 31 October 2027; the first, summer-time one.
		{"2027-10-31T02:30", time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC), true},
		// One-digit fields and time zone suffixes are not datetime-local values.
		{"2026-12-24T8:00", time.Time{}, false},
		{"2026-12-24T18:00Z", time.Time{}, false},
		{"2026-12-24T18:00:30", time.Date(2026, 12, 24, 17, 0, 30, 0, time.UTC), true},
		// The horizon is inclusive.
		{"2028-12-10T13:00", time.Date(2028, 12, 10, 12, 0, 0, 0, time.UTC), true},
		{"2028-12-10T13:01", time.Time{}, false},
		{"2026-12-09T13:00", time.Time{}, false}, // Exactly now in Berlin.
		{"2026-12-09T13:01", time.Date(2026, 12, 9, 12, 1, 0, 0, time.UTC), true},
		{"2026-13-01T10:00", time.Time{}, false},
		{"2026-12-24 18:00", time.Time{}, false},
		{"", time.Time{}, false},
		{"2026-12-24T18:00:00.000", time.Time{}, false},
	} {
		got, err := parseLocalTime(tc.value, berlin, now)
		if (err == nil) != tc.ok || tc.ok && got != tc.want.Unix() {
			t.Errorf("parseLocalTime(%q) = %v, %v; want %v ok=%t", tc.value, time.Unix(got, 0).UTC(), err, tc.want, tc.ok)
		}
	}
	if _, err := parseLocalTime("2026-12-24T18:00", nil, now); err != nil {
		t.Fatal("nil location should read UTC", err)
	}
}
