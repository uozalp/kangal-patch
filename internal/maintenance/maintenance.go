package maintenance

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // embed the IANA database so zones resolve regardless of the container image

	"github.com/uozalp/kangal-patch/api/v1alpha1"
)

// IsInMaintenanceWindow checks if the current time is within an allowed maintenance window
func IsInMaintenanceWindow(spec *v1alpha1.MaintenanceSpec, now time.Time) (bool, string) {
	// If no maintenance spec is provided, always allow patching
	if spec == nil {
		return true, ""
	}

	loc, err := location(spec.TimeZone)
	if err != nil {
		return false, err.Error()
	}
	now = now.In(loc)

	// Check if current date is excluded
	if isExcludedDate(spec.ExcludeDates, now) {
		return false, fmt.Sprintf("current date %s is in excluded dates", now.Format("2006-01-02"))
	}

	// If no windows are defined, allow patching
	if len(spec.Windows) == 0 {
		return true, ""
	}

	// Check if current time is within any enabled window
	for _, window := range spec.Windows {
		if window.Disabled {
			continue
		}

		inWindow, err := isInWindow(window, now)
		if err != nil {
			// An invalid window never matches; the other windows are still checked
			continue
		}
		if inWindow {
			return true, ""
		}
	}

	return false, "current time is not within any maintenance window"
}

// location resolves an IANA time zone name; empty means UTC.
func location(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	// "Local" would silently follow the operator host's zone.
	if name == "Local" {
		return nil, fmt.Errorf("invalid timeZone %q: use an IANA name such as Europe/Copenhagen", name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("invalid timeZone %q: %w", name, err)
	}
	return loc, nil
}

// isExcludedDate checks if the calendar date of now, in its own location, is in the excluded dates list
func isExcludedDate(excludeDates []string, now time.Time) bool {
	currentDate := now.Format("2006-01-02")
	for _, excludeDate := range excludeDates {
		if excludeDate == currentDate {
			return true
		}
	}
	return false
}

// isInWindow checks if the given time is within the maintenance window.
// The window is evaluated in the location of now.
func isInWindow(window v1alpha1.MaintenanceWindow, now time.Time) (bool, error) {
	nowInTZ := now

	// Parse start and end times
	startTime, err := parseTimeOfDay(window.StartTime, nowInTZ)
	if err != nil {
		return false, fmt.Errorf("invalid start time: %w", err)
	}

	endTime, err := parseTimeOfDay(window.EndTime, nowInTZ)
	if err != nil {
		return false, fmt.Errorf("invalid end time: %w", err)
	}

	// Check if current time is within the window
	// Handle case where window spans midnight
	if endTime.Before(startTime) {
		// Window spans midnight (e.g., 22:00 - 02:00): the listed day owns the evening part,
		// the previous day's entry owns the after-midnight part.
		evening := !nowInTZ.Before(startTime) && isDayMatch(window.Days, nowInTZ)
		morning := nowInTZ.Before(endTime) && isDayMatch(window.Days, nowInTZ.AddDate(0, 0, -1))
		return evening || morning, nil
	}

	// Normal case
	return !nowInTZ.Before(startTime) && nowInTZ.Before(endTime) && isDayMatch(window.Days, nowInTZ), nil
}

// isDayMatch checks if the current day matches the window's day specification
func isDayMatch(days []string, now time.Time) bool {
	// If no days specified, match all days
	if len(days) == 0 {
		return true
	}

	// Check for special "Any" value
	for _, day := range days {
		if strings.EqualFold(day, "Any") || strings.EqualFold(day, "All") {
			return true
		}
	}

	// Get current weekday
	currentDay := now.Weekday().String()
	currentDayShort := currentDay[:3] // e.g., "Mon", "Tue"

	// Check if current day is in the list
	for _, day := range days {
		// Match full name (case-insensitive)
		if strings.EqualFold(day, currentDay) {
			return true
		}
		// Match 3-letter abbreviation (case-insensitive)
		if strings.EqualFold(day, currentDayShort) {
			return true
		}
	}

	return false
}

// parseTimeOfDay parses a time string in HH:MM format and returns a time.Time
// with the date set to the given reference date
func parseTimeOfDay(timeStr string, referenceDate time.Time) (time.Time, error) {
	parts := strings.Split(timeStr, ":")
	if len(parts) != 2 {
		return time.Time{}, fmt.Errorf("invalid time format: %s", timeStr)
	}

	var hour, minute int
	_, err := fmt.Sscanf(timeStr, "%d:%d", &hour, &minute)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse time: %w", err)
	}

	y, m, d := referenceDate.Date()
	loc := referenceDate.Location()
	t := time.Date(y, m, d, hour, minute, 0, 0, loc)
	if t.Hour() == hour && t.Minute() == minute {
		return t, nil
	}

	// The wall time falls in a DST gap (e.g. 02:30 when clocks jump 02:00 -> 03:00).
	// time.Date does not guarantee which side it picks, so interpret it with the
	// pre-transition offset, which shifts it forward by the gap length (02:30 -> 03:30).
	_, offsetBefore := t.Add(-24 * time.Hour).Zone()
	wall := time.Date(y, m, d, hour, minute, 0, 0, time.UTC)
	return wall.Add(-time.Duration(offsetBefore) * time.Second).In(loc), nil
}

// NextMaintenanceWindow returns the next time a maintenance window will open
// Useful for determining when to retry if outside maintenance window
func NextMaintenanceWindow(spec *v1alpha1.MaintenanceSpec, now time.Time) (time.Time, error) {
	if spec == nil {
		return now, nil
	}

	loc, err := location(spec.TimeZone)
	if err != nil {
		return time.Time{}, err
	}
	now = now.In(loc)

	// Without windows only excluded dates block: the next open time is the start of the first free day.
	if len(spec.Windows) == 0 {
		for i := range 366 {
			d := now.AddDate(0, 0, i)
			if isExcludedDate(spec.ExcludeDates, d) {
				continue
			}
			if i == 0 {
				return now, nil
			}
			return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc), nil
		}
		return time.Time{}, fmt.Errorf("every day in the next year is excluded")
	}

	var nextWindow time.Time
	found := false

	// Look 8 days ahead so a weekly window that closed earlier today is found again next week.
	for i := range 8 {
		checkDate := now.AddDate(0, 0, i)

		// Skip excluded dates
		if isExcludedDate(spec.ExcludeDates, checkDate) {
			continue
		}

		for _, window := range spec.Windows {
			if window.Disabled {
				continue
			}

			if !isDayMatch(window.Days, checkDate) {
				continue
			}

			startTime, err := parseTimeOfDay(window.StartTime, checkDate)
			if err != nil {
				continue
			}

			// If this start time is in the future (or now) and earlier than our current best
			if (startTime.After(now) || startTime.Equal(now)) && (!found || startTime.Before(nextWindow)) {
				nextWindow = startTime
				found = true
			}
		}
	}

	if !found {
		return time.Time{}, fmt.Errorf("no maintenance window found in the next 8 days")
	}

	return nextWindow, nil
}
