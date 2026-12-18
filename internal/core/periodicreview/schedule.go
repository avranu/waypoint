package periodicreview

import (
	"fmt"
	"strings"
	"time"
)

const (
	dailyOverdueThreshold   = 36 * time.Hour
	weeklyOverdueThreshold  = 9 * 24 * time.Hour
	monthlyOverdueThreshold = 35 * 24 * time.Hour
)

// DuePeriodKey reports whether the current cadence period has reached its
// scheduled time in tz at now, returning the canonical period key:
//   - daily:   YYYY-MM-DD
//   - weekly:  YYYY-Www (ISO 8601 week, Monday=1 .. Sunday=7)
//   - monthly: YYYY-MM
//
// Returns ("", false) when the schedule is disabled, invalid, or the scheduled
// time for the current period has not yet arrived.
func DuePeriodKey(cadence string, sched CadenceSchedule, tz string, now time.Time) (string, bool) {
	if !sched.Enabled || !ValidCadence(cadence) {
		return "", false
	}
	loc := loadLocationOrUTC(tz)
	local := now.In(loc)
	hour, min := scheduleTimeOrDefault(cadence, sched.At)

	switch cadence {
	case CadenceDaily:
		target := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
		if local.Before(target) {
			return "", false
		}
		return local.Format("2006-01-02"), true

	case CadenceWeekly:
		if sched.Weekday < 0 || sched.Weekday > 6 {
			return "", false
		}
		dayOffset := isoWeekday(time.Weekday(sched.Weekday)) - isoWeekday(local.Weekday())
		target := time.Date(local.Year(), local.Month(), local.Day()+dayOffset, hour, min, 0, 0, loc)
		if local.Before(target) {
			return "", false
		}
		isoYear, isoWeek := target.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", isoYear, isoWeek), true

	case CadenceMonthly:
		day := sched.MonthDay
		if day == 0 {
			day = 1
		}
		if day < 1 || day > 28 {
			return "", false
		}
		target := time.Date(local.Year(), local.Month(), day, hour, min, 0, 0, loc)
		if local.Before(target) {
			return "", false
		}
		return local.Format("2006-01"), true

	default:
		return "", false
	}
}

// NextScheduledAt returns the next strictly-future scheduled run timestamp in tz
// after now, or the zero time when the schedule is disabled or invalid.
func NextScheduledAt(cadence string, sched CadenceSchedule, tz string, now time.Time) time.Time {
	if !sched.Enabled || !ValidCadence(cadence) {
		return time.Time{}
	}
	loc := loadLocationOrUTC(tz)
	local := now.In(loc)
	hour, min := scheduleTimeOrDefault(cadence, sched.At)

	switch cadence {
	case CadenceDaily:
		cand := time.Date(local.Year(), local.Month(), local.Day(), hour, min, 0, 0, loc)
		if !cand.After(local) {
			cand = time.Date(local.Year(), local.Month(), local.Day()+1, hour, min, 0, 0, loc)
		}
		return cand

	case CadenceWeekly:
		if sched.Weekday < 0 || sched.Weekday > 6 {
			return time.Time{}
		}
		dayOffset := isoWeekday(time.Weekday(sched.Weekday)) - isoWeekday(local.Weekday())
		cand := time.Date(local.Year(), local.Month(), local.Day()+dayOffset, hour, min, 0, 0, loc)
		if !cand.After(local) {
			cand = time.Date(local.Year(), local.Month(), local.Day()+dayOffset+7, hour, min, 0, 0, loc)
		}
		return cand

	case CadenceMonthly:
		day := sched.MonthDay
		if day == 0 {
			day = 1
		}
		if day < 1 || day > 28 {
			return time.Time{}
		}
		cand := time.Date(local.Year(), local.Month(), day, hour, min, 0, 0, loc)
		if !cand.After(local) {
			cand = time.Date(local.Year(), local.Month()+1, day, hour, min, 0, 0, loc)
		}
		return cand

	default:
		return time.Time{}
	}
}

// IsOverdue reports whether an enabled cadence has gone longer than its grace
// window since lastSuccess without a successful run (daily >36h, weekly >9d,
// monthly >35d). Returns false when disabled or when lastSuccess is nil/zero.
func IsOverdue(cadence string, sched CadenceSchedule, tz string, lastSuccess *time.Time, now time.Time) bool {
	if !sched.Enabled || !ValidCadence(cadence) {
		return false
	}
	if lastSuccess == nil || lastSuccess.IsZero() {
		return false
	}
	_ = loadLocationOrUTC(tz)

	var threshold time.Duration
	switch cadence {
	case CadenceDaily:
		threshold = dailyOverdueThreshold
	case CadenceWeekly:
		threshold = weeklyOverdueThreshold
	case CadenceMonthly:
		threshold = monthlyOverdueThreshold
	default:
		return false
	}
	return now.Sub(*lastSuccess) > threshold
}

func loadLocationOrUTC(tz string) *time.Location {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

func scheduleTimeOrDefault(cadence, at string) (int, int) {
	if h, m, ok := parseHHMM(strings.TrimSpace(at)); ok {
		return h, m
	}
	switch cadence {
	case CadenceWeekly:
		h, m, _ := parseHHMM(DefaultWeeklyAt)
		return h, m
	case CadenceMonthly:
		h, m, _ := parseHHMM(DefaultMonthlyAt)
		return h, m
	default:
		h, m, _ := parseHHMM(DefaultDailyAt)
		return h, m
	}
}

// isoWeekday converts Go's time.Weekday (Sunday=0 .. Saturday=6) into ISO 8601
// weekday numbering (Monday=1 .. Sunday=7).
func isoWeekday(w time.Weekday) int {
	if w == time.Sunday {
		return 7
	}
	return int(w)
}
