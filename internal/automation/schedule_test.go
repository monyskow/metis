package automation

import (
	"math"
	"testing"
	"time"

	// The zones must be there on a machine without a zone database, such as
	// Windows.
	_ "time/tzdata"
)

func loadZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

// parseTime reads a time with its offset from UTC, because a local time alone
// is ambiguous when the clock change repeats it.
func parseTime(t *testing.T, text string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// checkTime compares the printed times, so that a right moment in a wrong zone
// is an error too.
func checkTime(t *testing.T, what string, got time.Time, want string) {
	t.Helper()
	if text := got.Format(time.RFC3339Nano); text != want {
		t.Errorf("%s is %s, want %s", what, text, want)
	}
}

func dailyTask(hour, minute int) Task {
	return Task{DailyAt: &TimeOfDay{Hour: hour, Minute: minute}}
}

func TestNextRunEvery(t *testing.T) {
	const planned = "2026-01-10T12:00:00+01:00"
	tests := []struct {
		name        string
		now         string
		wantNext    string
		wantSkipped int
	}{
		{"ended before the next planned time", "2026-01-10T12:00:07+01:00", "2026-01-10T12:00:15+01:00", 0},
		{"just before the next planned time", "2026-01-10T12:00:14.999+01:00", "2026-01-10T12:00:15+01:00", 0},
		{"at the next planned time", "2026-01-10T12:00:15+01:00", "2026-01-10T12:00:30+01:00", 1},
		{"after three planned times", "2026-01-10T12:00:50+01:00", "2026-01-10T12:01:00+01:00", 3},
		{"clock set back a little", "2026-01-10T11:59:55+01:00", "2026-01-10T12:00:15+01:00", 0},
		{"clock set back by one interval", "2026-01-10T11:59:45+01:00", "2026-01-10T12:00:15+01:00", 0},
		{"clock set back by more than one interval", "2026-01-10T11:59:44+01:00", "2026-01-10T11:59:59+01:00", 0},
		{"clock set back by a day", "2026-01-09T12:00:05+01:00", "2026-01-09T12:00:20+01:00", 0},
	}
	zone := loadZone(t, "Europe/Warsaw")
	task := Task{Every: 15 * time.Second}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			next, skipped := task.NextRun(parseTime(t, planned), parseTime(t, test.now), zone)
			checkTime(t, "next run", next, test.wantNext)
			if skipped != test.wantSkipped {
				t.Errorf("skipped is %d, want %d", skipped, test.wantSkipped)
			}
		})
	}
}

// An interval is real time, so a clock change neither delays nor repeats runs.
func TestNextRunEveryAcrossClockChange(t *testing.T) {
	zone := loadZone(t, "Europe/Warsaw")
	planned := parseTime(t, "2026-03-29T01:45:00+01:00")
	next, skipped := Task{Every: 30 * time.Minute}.NextRun(planned, planned, zone)
	checkTime(t, "next run", next, "2026-03-29T03:15:00+02:00")
	if skipped != 0 {
		t.Errorf("skipped is %d, want 0", skipped)
	}
}

func TestNextRunDaily(t *testing.T) {
	tests := []struct {
		name        string
		zone        string
		task        Task
		planned     string
		now         string
		wantNext    string
		wantSkipped int
	}{
		{
			"next day, over the end of the year", "Europe/Warsaw", dailyTask(4, 0),
			"2026-12-31T04:00:00+01:00", "2026-12-31T04:10:00+01:00", "2027-01-01T04:00:00+01:00", 0,
		},
		{
			"ran past two planned times", "Europe/Warsaw", dailyTask(4, 0),
			"2026-01-10T04:00:00+01:00", "2026-01-12T04:00:00+01:00", "2026-01-13T04:00:00+01:00", 2,
		},
		{
			"clock set back by minutes does not run twice", "Europe/Warsaw", dailyTask(4, 0),
			"2026-01-10T04:00:00+01:00", "2026-01-10T03:50:00+01:00", "2026-01-11T04:00:00+01:00", 0,
		},
		{
			"clock set back by minutes over midnight does not run twice", "Europe/Warsaw", dailyTask(0, 5),
			"2026-01-10T00:05:00+01:00", "2026-01-09T23:55:00+01:00", "2026-01-11T00:05:00+01:00", 0,
		},
		{
			"clock set back by half a day", "Europe/Warsaw", dailyTask(4, 0),
			"2026-01-10T04:00:00+01:00", "2026-01-09T16:00:00+01:00", "2026-01-11T04:00:00+01:00", 0,
		},
		{
			"clock set back by more than half a day", "Europe/Warsaw", dailyTask(4, 0),
			"2026-01-10T04:00:00+01:00", "2026-01-09T15:59:59+01:00", "2026-01-10T04:00:00+01:00", 0,
		},
		{
			"clock set back by a day while the task ran", "Europe/Warsaw", dailyTask(4, 0),
			"2026-01-11T04:00:00+01:00", "2026-01-10T04:00:05+01:00", "2026-01-11T04:00:00+01:00", 0,
		},
		{
			"clock set back by a month", "Europe/Warsaw", dailyTask(4, 0),
			"2026-02-10T04:00:00+01:00", "2026-01-10T05:00:00+01:00", "2026-01-11T04:00:00+01:00", 0,
		},
		{
			"same local time after the clock goes forward", "Europe/Warsaw", dailyTask(4, 0),
			"2026-03-28T04:00:00+01:00", "2026-03-28T04:10:00+01:00", "2026-03-29T04:00:00+02:00", 0,
		},
		{
			"same local time after the clock goes back", "Europe/Warsaw", dailyTask(4, 0),
			"2026-10-24T04:00:00+02:00", "2026-10-24T04:10:00+02:00", "2026-10-25T04:00:00+01:00", 0,
		},
		{
			"skipped time runs at the clock change", "Europe/Warsaw", dailyTask(2, 30),
			"2026-03-28T02:30:00+01:00", "2026-03-28T02:40:00+01:00", "2026-03-29T03:00:00+02:00", 0,
		},
		{
			"usual time again on the day after a skipped time", "Europe/Warsaw", dailyTask(2, 30),
			"2026-03-29T03:00:00+02:00", "2026-03-29T03:10:00+02:00", "2026-03-30T02:30:00+02:00", 0,
		},
		{
			"repeated time runs at its first pass", "Europe/Warsaw", dailyTask(2, 30),
			"2026-10-24T02:30:00+02:00", "2026-10-24T02:40:00+02:00", "2026-10-25T02:30:00+02:00", 0,
		},
		{
			"repeated time does not run at its second pass", "Europe/Warsaw", dailyTask(2, 30),
			"2026-10-25T02:30:00+02:00", "2026-10-25T02:10:00+01:00", "2026-10-26T02:30:00+01:00", 0,
		},
		{
			"start of the repeated hour", "Europe/Warsaw", dailyTask(2, 0),
			"2026-10-24T02:00:00+02:00", "2026-10-24T02:10:00+02:00", "2026-10-25T02:00:00+02:00", 0,
		},
		{
			"end of the repeated hour runs after it", "Europe/Warsaw", dailyTask(3, 0),
			"2026-10-24T03:00:00+02:00", "2026-10-24T03:10:00+02:00", "2026-10-25T03:00:00+01:00", 0,
		},
		{
			"skipped time west of UTC", "America/New_York", dailyTask(2, 30),
			"2026-03-07T02:30:00-05:00", "2026-03-07T02:40:00-05:00", "2026-03-08T03:00:00-04:00", 0,
		},
		{
			"repeated time west of UTC", "America/New_York", dailyTask(1, 30),
			"2026-10-31T01:30:00-04:00", "2026-10-31T01:40:00-04:00", "2026-11-01T01:30:00-04:00", 0,
		},
		{
			"skipped midnight", "America/Sao_Paulo", dailyTask(0, 0),
			"2018-11-03T00:00:00-03:00", "2018-11-03T00:10:00-03:00", "2018-11-04T01:00:00-02:00", 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			zone := loadZone(t, test.zone)
			next, skipped := test.task.NextRun(parseTime(t, test.planned), parseTime(t, test.now), zone)
			checkTime(t, "next run", next, test.wantNext)
			if skipped != test.wantSkipped {
				t.Errorf("skipped is %d, want %d", skipped, test.wantSkipped)
			}
		})
	}
}

func TestFirstRun(t *testing.T) {
	tests := []struct {
		name  string
		task  Task
		start string
		want  string
	}{
		{"every waits one interval", Task{Every: 15 * time.Second}, "2026-01-10T12:00:07+01:00", "2026-01-10T12:00:22+01:00"},
		{"daily time still to come today", dailyTask(4, 0), "2026-01-10T03:59:59+01:00", "2026-01-10T04:00:00+01:00"},
		{"daily time just passed", dailyTask(4, 0), "2026-01-10T04:00:01+01:00", "2026-01-11T04:00:00+01:00"},
		// 23:30 UTC is already the next day in Warsaw.
		{"start given in another zone", dailyTask(4, 0), "2026-01-10T23:30:00Z", "2026-01-11T04:00:00+01:00"},
		{"start between two passes of a repeated time", dailyTask(2, 30), "2026-10-25T02:10:00+01:00", "2026-10-26T02:30:00+01:00"},
		{"start after the clock change skipped the time", dailyTask(2, 30), "2026-03-29T03:00:01+02:00", "2026-03-30T02:30:00+02:00"},
	}
	zone := loadZone(t, "Europe/Warsaw")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkTime(t, "first run", test.task.FirstRun(parseTime(t, test.start), zone), test.want)
		})
	}
}

func TestRetryWait(t *testing.T) {
	const longest = time.Duration(math.MaxInt64)
	tests := []struct {
		name  string
		retry *Retry
		want  []time.Duration
	}{
		{"no retry", nil, nil},
		{
			"example of docs/automation.md",
			&Retry{Count: 3, Delay: 5 * time.Minute, MaxDelay: 15 * time.Minute},
			[]time.Duration{5 * time.Minute, 10 * time.Minute, 15 * time.Minute},
		},
		{
			"stays at max_delay",
			&Retry{Count: 4, Delay: time.Minute, MaxDelay: 2 * time.Minute},
			[]time.Duration{time.Minute, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute},
		},
		{
			"delay above max_delay",
			&Retry{Count: 2, Delay: time.Hour, MaxDelay: time.Minute},
			[]time.Duration{time.Minute, time.Minute},
		},
		{
			"doubling would overflow",
			&Retry{Count: 2, Delay: longest/2 + 1, MaxDelay: longest},
			[]time.Duration{longest/2 + 1, longest},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := Task{Retry: test.retry}
			for i, want := range test.want {
				if wait, ok := task.RetryWait(i + 1); !ok || wait != want {
					t.Errorf("wait before retry %d is %s, %t, want %s, true", i+1, wait, ok, want)
				}
			}
			if wait, ok := task.RetryWait(len(test.want) + 1); ok {
				t.Errorf("there is a retry %d after %s, want none", len(test.want)+1, wait)
			}
		})
	}
}
