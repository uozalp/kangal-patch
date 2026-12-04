package maintenance

import (
	"strings"
	"testing"
	"time"

	"github.com/uozalp/kangal-patch/api/v1alpha1"
)

func TestIsInMaintenanceWindow(t *testing.T) {
	night := v1alpha1.MaintenanceWindow{Days: []string{"Sun"}, StartTime: "23:00", EndTime: "01:00"}
	tests := []struct {
		name string
		spec *v1alpha1.MaintenanceSpec
		at   string
		want bool
	}{
		{"nil spec always allows", nil, "2026-10-12T12:00:00Z", true},
		{"no windows always allows", &v1alpha1.MaintenanceSpec{}, "2026-10-12T12:00:00Z", true},
		{"excluded date blocks", &v1alpha1.MaintenanceSpec{ExcludeDates: []string{"2026-10-12"}, Windows: []v1alpha1.MaintenanceWindow{{StartTime: "00:00", EndTime: "23:59"}}}, "2026-10-12T12:00:00Z", false},
		{"disabled window is skipped", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{{StartTime: "00:00", EndTime: "23:59", Disabled: true}}}, "2026-10-12T12:00:00Z", false},
		{"invalid window is skipped, valid one still matches", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{{StartTime: "bad", EndTime: "02:00"}, {StartTime: "10:00", EndTime: "14:00"}}}, "2026-10-12T12:00:00Z", true},
		{"sunday night window, evening", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{night}}, "2026-10-11T23:30:00Z", true},
		{"sunday night window, monday tail", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{night}}, "2026-10-12T00:30:00Z", true},
		{"sunday night window, monday after end", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{night}}, "2026-10-12T01:00:00Z", false},
		{"any day matches", &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Any"}, StartTime: "10:00", EndTime: "14:00"}}}, "2026-10-14T12:00:00Z", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tc.at)
			if got, _ := IsInMaintenanceWindow(tc.spec, now); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNextMaintenanceWindow(t *testing.T) {
	spec := &v1alpha1.MaintenanceSpec{
		ExcludeDates: []string{"2026-10-12"},
		Windows:      []v1alpha1.MaintenanceWindow{{Days: []string{"Mon", "Tue"}, StartTime: "22:00", EndTime: "02:00"}},
	}
	now, _ := time.Parse(time.RFC3339, "2026-10-12T08:00:00Z") // Monday, excluded
	got, err := NextMaintenanceWindow(spec, now)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := time.Parse(time.RFC3339, "2026-10-13T22:00:00Z"); !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}

	if _, err := NextMaintenanceWindow(&v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Mon"}, StartTime: "22:00", EndTime: "02:00"}}, ExcludeDates: []string{"2026-10-12", "2026-10-19"}}, now); err == nil {
		t.Fatal("want error when every candidate day is excluded")
	}
}

func TestNextMaintenanceWindowWeeklyWindowJustClosed(t *testing.T) {
	spec := &v1alpha1.MaintenanceSpec{Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Mon"}, StartTime: "09:00", EndTime: "10:00"}}}
	now, _ := time.Parse(time.RFC3339, "2026-10-12T10:00:00Z") // Monday, window just closed
	got, err := NextMaintenanceWindow(spec, now)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := time.Parse(time.RFC3339, "2026-10-19T09:00:00Z"); !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestNextMaintenanceWindowWithoutWindowsSkipsExcludedDates(t *testing.T) {
	spec := &v1alpha1.MaintenanceSpec{ExcludeDates: []string{"2026-10-12", "2026-10-13"}}
	now, _ := time.Parse(time.RFC3339, "2026-10-12T08:00:00Z")
	got, err := NextMaintenanceWindow(spec, now)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := time.Parse(time.RFC3339, "2026-10-14T00:00:00Z"); !got.Equal(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestIsInWindowCrossesMidnight(t *testing.T) {
	w := v1alpha1.MaintenanceWindow{Days: []string{"Monday"}, StartTime: "22:00", EndTime: "02:00"}
	// 2026-10-12 is a Monday.
	tests := []struct {
		at   string
		want bool
	}{
		{"2026-10-12T21:59:00Z", false},
		{"2026-10-12T22:00:00Z", true},
		{"2026-10-13T01:00:00Z", true},  // Tuesday, tail of Monday's window
		{"2026-10-13T02:00:00Z", false}, // end exclusive
		{"2026-10-12T01:00:00Z", false}, // Monday morning is Sunday's window
		{"2026-10-13T22:30:00Z", false}, // Tuesday evening
	}
	for _, tc := range tests {
		now, _ := time.Parse(time.RFC3339, tc.at)
		got, err := isInWindow(w, now)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v (err %v), want %v", tc.at, got, err, tc.want)
		}
	}
}

func TestIsInMaintenanceWindowTimeZones(t *testing.T) {
	mondayNight := []v1alpha1.MaintenanceWindow{{Days: []string{"Mon"}, StartTime: "01:00", EndTime: "05:00"}}
	tests := []struct {
		name    string
		tz      string
		windows []v1alpha1.MaintenanceWindow
		at      string
		want    bool
	}{
		// Europe/Copenhagen: CET (+01:00) in winter, CEST (+02:00) in summer.
		{"copenhagen winter, inside", "Europe/Copenhagen", mondayNight, "2026-01-12T00:30:00Z", true},
		{"copenhagen winter, after end", "Europe/Copenhagen", mondayNight, "2026-01-12T04:30:00Z", false},
		{"copenhagen winter, UTC time would match but local does not", "Europe/Copenhagen", mondayNight, "2026-01-12T04:01:00Z", false},
		{"copenhagen summer, sunday UTC is monday local", "Europe/Copenhagen", mondayNight, "2026-07-12T23:30:00Z", true},
		{"copenhagen summer, after end", "Europe/Copenhagen", mondayNight, "2026-07-13T03:30:00Z", false},

		// Zones without daylight saving.
		{"tokyo, sunday UTC is monday local", "Asia/Tokyo", mondayNight, "2026-07-12T16:30:00Z", true},
		{"tokyo, before start", "Asia/Tokyo", mondayNight, "2026-07-12T15:30:00Z", false},
		{"kolkata half-hour offset, inside", "Asia/Kolkata", mondayNight, "2026-07-12T19:30:00Z", true},
		{"kolkata half-hour offset, just before start", "Asia/Kolkata", mondayNight, "2026-07-12T19:29:00Z", false},
		{"UTC by name", "UTC", mondayNight, "2026-07-13T01:30:00Z", true},
		{"empty means UTC", "", mondayNight, "2026-07-13T00:30:00Z", false},

		// Southern hemisphere: Sydney is on DST (+11:00) in January, standard (+10:00) in July.
		{"sydney summer DST, inside", "Australia/Sydney", mondayNight, "2026-01-11T14:30:00Z", true},
		{"sydney summer DST, standard offset would be outside", "Australia/Sydney", mondayNight, "2026-01-11T18:30:00Z", false},
		{"sydney winter standard, inside", "Australia/Sydney", mondayNight, "2026-07-12T15:30:00Z", true},

		// Window spanning midnight in a local zone.
		{"new york overnight window, tail after local midnight", "America/New_York",
			[]v1alpha1.MaintenanceWindow{{Days: []string{"Fri"}, StartTime: "22:00", EndTime: "02:00"}}, "2026-07-11T05:30:00Z", true},
		{"new york overnight window, after end", "America/New_York",
			[]v1alpha1.MaintenanceWindow{{Days: []string{"Fri"}, StartTime: "22:00", EndTime: "02:00"}}, "2026-07-11T06:00:00Z", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tc.at)
			spec := &v1alpha1.MaintenanceSpec{TimeZone: tc.tz, Windows: tc.windows}
			if got, msg := IsInMaintenanceWindow(spec, now); got != tc.want {
				t.Fatalf("got %v (%s), want %v", got, msg, tc.want)
			}
		})
	}
}

func TestIsInMaintenanceWindowDSTTransitions(t *testing.T) {
	// America/New_York 2026-03-08: 02:00 EST jumps to 03:00 EDT, so 02:00-03:00 does not exist.
	springForward := []v1alpha1.MaintenanceWindow{{Days: []string{"Sun"}, StartTime: "02:00", EndTime: "04:00"}}
	gapStart := []v1alpha1.MaintenanceWindow{{Days: []string{"Sun"}, StartTime: "02:30", EndTime: "05:00"}}
	// America/New_York 2026-11-01: 02:00 EDT falls back to 01:00 EST, so 01:00-02:00 happens twice.
	fallBack := []v1alpha1.MaintenanceWindow{{Days: []string{"Sun"}, StartTime: "00:00", EndTime: "03:00"}}
	tests := []struct {
		name    string
		windows []v1alpha1.MaintenanceWindow
		at      string
		want    bool
	}{
		{"spring forward, before window (01:30 EST)", springForward, "2026-03-08T06:30:00Z", false},
		{"spring forward, opens at 03:00 EDT", springForward, "2026-03-08T07:00:00Z", true},
		{"spring forward, inside (03:30 EDT)", springForward, "2026-03-08T07:30:00Z", true},
		{"spring forward, closes at 04:00 EDT", springForward, "2026-03-08T08:00:00Z", false},
		{"spring forward, start inside gap shifts forward (03:15 EDT)", gapStart, "2026-03-08T07:15:00Z", false},
		{"spring forward, start inside gap opens at 03:30 EDT", gapStart, "2026-03-08T07:30:00Z", true},
		{"fall back, opens at 00:00 EDT", fallBack, "2026-11-01T04:00:00Z", true},
		{"fall back, first 01:30 (EDT)", fallBack, "2026-11-01T05:30:00Z", true},
		{"fall back, second 01:30 (EST)", fallBack, "2026-11-01T06:30:00Z", true},
		{"fall back, 02:30 EST is still inside", fallBack, "2026-11-01T07:30:00Z", true},
		{"fall back, closes at 03:00 EST", fallBack, "2026-11-01T08:00:00Z", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tc.at)
			spec := &v1alpha1.MaintenanceSpec{TimeZone: "America/New_York", Windows: tc.windows}
			if got, msg := IsInMaintenanceWindow(spec, now); got != tc.want {
				t.Fatalf("got %v (%s), want %v", got, msg, tc.want)
			}
		})
	}
}

func TestExcludeDatesUseTimeZone(t *testing.T) {
	spec := &v1alpha1.MaintenanceSpec{
		TimeZone:     "Europe/Copenhagen",
		ExcludeDates: []string{"2026-12-24"},
		Windows:      []v1alpha1.MaintenanceWindow{{StartTime: "00:00", EndTime: "23:59"}},
	}
	tests := []struct {
		at   string
		want bool
	}{
		{"2026-12-23T22:30:00Z", true},  // 23:30 on the 23rd locally
		{"2026-12-23T23:30:00Z", false}, // 00:30 on the 24th locally, although still the 23rd in UTC
		{"2026-12-24T23:30:00Z", true},  // 00:30 on the 25th locally, although still the 24th in UTC
	}
	for _, tc := range tests {
		now, _ := time.Parse(time.RFC3339, tc.at)
		if got, msg := IsInMaintenanceWindow(spec, now); got != tc.want {
			t.Errorf("%s: got %v (%s), want %v", tc.at, got, msg, tc.want)
		}
	}
}

func TestInvalidTimeZone(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-07-13T12:00:00Z")
	for _, tz := range []string{"Mars/Olympus_Mons", "Local", "+02:00"} {
		spec := &v1alpha1.MaintenanceSpec{TimeZone: tz}
		if got, msg := IsInMaintenanceWindow(spec, now); got || !strings.Contains(msg, "invalid timeZone") {
			t.Errorf("%q: got %v (%s), want blocked with invalid timeZone message", tz, got, msg)
		}
		if _, err := NextMaintenanceWindow(spec, now); err == nil {
			t.Errorf("%q: want error from NextMaintenanceWindow", tz)
		}
	}
}

func TestNextMaintenanceWindowTimeZones(t *testing.T) {
	tests := []struct {
		name string
		spec *v1alpha1.MaintenanceSpec
		now  string
		want string
	}{
		{
			"copenhagen summer evening window",
			&v1alpha1.MaintenanceSpec{TimeZone: "Europe/Copenhagen", Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Mon"}, StartTime: "22:00", EndTime: "02:00"}}},
			"2026-07-13T08:00:00Z", "2026-07-13T20:00:00Z",
		},
		{
			"copenhagen before DST starts uses CET",
			&v1alpha1.MaintenanceSpec{TimeZone: "Europe/Copenhagen", Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Sun"}, StartTime: "01:00", EndTime: "05:00"}}},
			"2026-03-28T12:00:00Z", "2026-03-29T00:00:00Z",
		},
		{
			"copenhagen after DST starts uses CEST",
			&v1alpha1.MaintenanceSpec{TimeZone: "Europe/Copenhagen", Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Mon"}, StartTime: "01:00", EndTime: "05:00"}}},
			"2026-03-28T12:00:00Z", "2026-03-29T23:00:00Z",
		},
		{
			"tokyo window opens on the next local day",
			&v1alpha1.MaintenanceSpec{TimeZone: "Asia/Tokyo", Windows: []v1alpha1.MaintenanceWindow{{Days: []string{"Tue"}, StartTime: "02:00", EndTime: "04:00"}}},
			"2026-07-13T12:00:00Z", "2026-07-13T17:00:00Z",
		},
		{
			"no windows, excluded local day ends at local midnight",
			&v1alpha1.MaintenanceSpec{TimeZone: "Europe/Copenhagen", ExcludeDates: []string{"2026-07-13"}},
			"2026-07-13T08:00:00Z", "2026-07-13T22:00:00Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tc.now)
			got, err := NextMaintenanceWindow(tc.spec, now)
			if err != nil {
				t.Fatal(err)
			}
			if want, _ := time.Parse(time.RFC3339, tc.want); !got.Equal(want) {
				t.Fatalf("got %s, want %s", got.UTC().Format(time.RFC3339), tc.want)
			}
		})
	}
}
