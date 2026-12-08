package domain

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// RunAt is the daily billing run's time of day, UTC (OQ-45).
type RunAt struct{ offset time.Duration }

var runAtPattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)

// ParseRunAt reads HH:MM, UTC.
func ParseRunAt(s string) (RunAt, error) {
	m := runAtPattern.FindStringSubmatch(s)
	if m == nil {
		return RunAt{}, fmt.Errorf("billing: %q is not a time of day (HH:MM, UTC)", s)
	}
	h, _ := strconv.Atoi(m[1])
	mins, _ := strconv.Atoi(m[2])
	return RunAt{offset: time.Duration(h)*time.Hour + time.Duration(mins)*time.Minute}, nil
}

// NextRun is the next run at or after now.
func NextRun(now time.Time, at RunAt) time.Time {
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(at.offset)
	if next.Before(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}
