package automation

import "time"

// dailyClockCorrection is how far the clock may be set before a task with
// DailyAt is planned again. After it was set back by up to half a day, skipping
// the repeated time leaves a gap between two runs that is closer to one day
// than running at it again.
const dailyClockCorrection = 12 * time.Hour

// FirstRun returns the first planned time of the task after metis-automation
// started. Nothing is caught up: a task with DailyAt whose time has passed
// today waits for tomorrow, and a task with Every waits one interval. zone is
// the time zone of DailyAt and of the result.
func (t Task) FirstRun(start time.Time, zone *time.Location) time.Time {
	if t.DailyAt != nil {
		return nextDaily(*t.DailyAt, start, zone)
	}
	return start.Add(t.Every).In(zone)
}

// NextRun returns the first planned time after both planned and now. planned
// is the planned start of the last run, not the time it really started, so
// that a late start does not move the later ones. skipped is the number of
// planned times after planned that are not after now: the task was still
// running at them. zone is the time zone of DailyAt and of the result.
//
// now is before planned when the clock of the server was set back. After a
// small correction the next run still counts from planned, so that no planned
// time runs twice. After a larger one, more than Every or for DailyAt more than
// dailyClockCorrection, that could stop the task for as long as the clock was
// wrong, so the task is planned again as by FirstRun.
func (t Task) NextRun(planned, now time.Time, zone *time.Location) (next time.Time, skipped int) {
	if planned.Sub(now) > t.clockCorrection() {
		return t.FirstRun(now, zone), 0
	}
	if t.DailyAt != nil {
		next = nextDaily(*t.DailyAt, planned, zone)
		for !next.After(now) {
			skipped++
			next = nextDaily(*t.DailyAt, next, zone)
		}
		return next, skipped
	}
	// Negative when the clock was set back by exactly one interval.
	passed := max(0, now.Sub(planned)/t.Every)
	return planned.Add((passed + 1) * t.Every).In(zone), int(passed)
}

// clockCorrection is the largest change of the clock that leaves the plan of
// the task as it is.
func (t Task) clockCorrection() time.Duration {
	if t.DailyAt != nil {
		return dailyClockCorrection
	}
	return t.Every
}

// RetryWait returns how long a failed task waits before the given retry, where
// 1 is the first one. ok is false when there is no such retry: the task has no
// Retry or has used all of them.
func (t Task) RetryWait(retry int) (wait time.Duration, ok bool) {
	if t.Retry == nil || retry > t.Retry.Count {
		return 0, false
	}
	wait = t.Retry.Delay
	for range retry - 1 {
		// Compared before doubling, so that a large MaxDelay cannot overflow.
		if wait > t.Retry.MaxDelay/2 {
			return t.Retry.MaxDelay, true
		}
		wait *= 2
	}
	return min(wait, t.Retry.MaxDelay), true
}

// nextDaily returns the first daily run after the given time.
func nextDaily(at TimeOfDay, after time.Time, zone *time.Location) time.Time {
	year, month, day := after.In(zone).Date()
	for {
		run := dailyRun(at, year, month, day, zone)
		if run.After(after) {
			return run
		}
		day++
	}
}

// dailyRun returns the first moment at which the local clock has reached the
// time at on the given day. When a clock change skips that time, this is the
// moment of the change; when a clock change repeats it, this is its first
// pass. day may be past the end of the month, as in time.Date.
//
// time.Date with zone does not promise which offset it uses in these two
// cases, so the periods with a constant offset are searched instead.
func dailyRun(at TimeOfDay, year int, month time.Month, day int, zone *time.Location) time.Time {
	clock := time.Date(year, month, day, at.Hour, at.Minute, 0, 0, time.UTC)
	// No zone is a full day away from UTC, so the search starts early enough.
	periodStart := clock.AddDate(0, 0, -1).In(zone)
	for {
		_, offset := periodStart.Zone()
		run := clock.Add(-time.Duration(offset) * time.Second).In(zone)
		if run.Before(periodStart) {
			return periodStart
		}
		_, periodEnd := periodStart.ZoneBounds()
		if periodEnd.IsZero() || run.Before(periodEnd) {
			return run
		}
		periodStart = periodEnd
	}
}
