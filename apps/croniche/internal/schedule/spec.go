// Package schedule validates cron specs, previews upcoming runs and counts missed runs.
package schedule

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // keep time zones available on hosts without tzdata

	cron "github.com/netresearch/go-cron"
)

const missedLimit = 100000

// OR semantics for day-of-month and day-of-week, as in crontab (the library default is AND).
var parser = cron.MustNewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow |
	cron.Descriptor | cron.DowOrDom | cron.StepWildcard | cron.StrictDays)

var descriptors = map[string]bool{
	"@hourly": true, "@daily": true, "@midnight": true, "@weekly": true,
	"@monthly": true, "@yearly": true, "@annually": true,
}

func fullSpec(spec, tz string) string { return "CRON_TZ=" + tz + " " + spec }

func parse(spec, tz string) (cron.Schedule, error) {
	spec = strings.TrimSpace(spec)
	switch {
	case spec == "":
		return nil, errors.New("schedule is empty")
	case strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ="):
		return nil, errors.New("set the time zone in its own field, not in the schedule")
	case strings.HasPrefix(spec, "@") && !descriptors[spec]:
		return nil, fmt.Errorf("unsupported schedule %q", spec)
	case tz == "" || tz == "Local" || strings.ContainsAny(tz, " \t\r\n"):
		return nil, fmt.Errorf("invalid time zone %q", tz)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("invalid time zone %q", tz)
	}
	return parser.Parse(fullSpec(spec, tz))
}

// Validate reports whether spec is a supported schedule in the time zone tz.
func Validate(spec, tz string) error {
	_, err := parse(spec, tz)
	return err
}

// Next returns the n runs after the given instant.
func Next(spec, tz string, after time.Time, n int) ([]time.Time, error) {
	s, err := parse(spec, tz)
	if err != nil {
		return nil, err
	}
	return cron.NextN(s, after, n), nil
}

// Missed counts runs in the open interval (since, now), up to 100 000, and returns the latest one.
func Missed(spec, tz string, since, now time.Time) (int, time.Time, error) {
	s, err := parse(spec, tz)
	if err != nil {
		return 0, time.Time{}, err
	}
	count := cron.CountWithLimit(s, since, now, missedLimit)
	if count == 0 {
		return 0, time.Time{}, nil
	}
	return count, cron.PrevN(s, now, 1)[0], nil
}
