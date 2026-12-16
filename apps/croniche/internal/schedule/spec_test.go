package schedule

import (
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	for _, s := range []string{"*/5 * * * *", "@daily", "0 0 * * 7"} {
		if err := Validate(s, "UTC"); err != nil {
			t.Errorf("Validate(%q): %v", s, err)
		}
	}
	for _, s := range []string{"", "*/60 * * * *", "0 0 30 2 *", "0 0 * * * *", "@every 1h", "@reboot",
		"@triggered", "TZ=UTC 0 0 * * *", "CRON_TZ=UTC 0 0 * * *", " \n ", "0 0 * * *\n@every 1h"} {
		if Validate(s, "UTC") == nil {
			t.Errorf("Validate(%q) accepted", s)
		}
	}
	for _, tz := range []string{"", "Local", "Bad/Zone", "UTC 0 0 * * *", "America/New York", "UTC\n"} {
		if Validate("@daily", tz) == nil {
			t.Errorf("tz %q accepted", tz)
		}
	}
	if err := Validate("  0 0 * * *\n", "UTC"); err != nil {
		t.Errorf("surrounding space: %v", err)
	}
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNextUsesCrontabDaySemantics(t *testing.T) {
	got, err := Next("0 0 13 * 5", "UTC", utc("2026-12-01T00:00:00Z"), 3)
	if err != nil {
		t.Fatal(err)
	}
	for i, w := range []string{"2026-12-04T00:00:00Z", "2026-12-11T00:00:00Z", "2026-12-13T00:00:00Z"} {
		if !got[i].Equal(utc(w)) {
			t.Errorf("run %d = %v, want %s", i, got[i], w)
		}
	}
}

func TestNextSpringForward(t *testing.T) {
	got, err := Next("30 2 * * *", "America/New_York", utc("2027-03-14T05:00:00Z"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := utc("2027-03-14T07:30:00Z"); !got[0].Equal(want) {
		t.Errorf("got %v, want %v", got[0], want)
	}
}

func TestMissed(t *testing.T) {
	n, last, err := Missed("*/5 * * * *", "UTC", utc("2026-12-17T00:00:00Z"), utc("2026-12-17T00:12:00Z"))
	if err != nil || n != 2 || !last.Equal(utc("2026-12-17T00:10:00Z")) {
		t.Errorf("got %d %v %v", n, last, err)
	}
	n, _, err = Missed("*/5 * * * *", "UTC", utc("2026-12-17T00:10:00Z"), utc("2026-12-17T00:12:00Z"))
	if err != nil || n != 0 {
		t.Errorf("got %d %v", n, err)
	}
}

func TestMissedCap(t *testing.T) {
	now := utc("2026-12-17T00:00:00Z")
	n, last, err := Missed("* * * * *", "UTC", now.AddDate(0, 0, -100), now)
	if err != nil || n != missedLimit || !last.Equal(now.Add(-time.Minute)) {
		t.Errorf("got %d %v %v", n, last, err)
	}
}
