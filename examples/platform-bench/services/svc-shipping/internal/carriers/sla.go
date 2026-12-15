package carriers

import (
	"strings"
	"time"
)

// SLAEstimator computes promised delivery dates from zone and service level.
// Weekends are skipped so a Friday express parcel is not promised a Sunday
// arrival.
type SLAEstimator struct {
	CutoffHour       int
	Holidays         map[string]bool
	Location         *time.Location
}

// DefaultSLAEstimator returns a calculator with a 15:00 local dispatch cutoff.
func DefaultSLAEstimator() SLAEstimator {
	return SLAEstimator{CutoffHour: 15, Holidays: map[string]bool{}}
}

// BaseTransitDays maps zone index and service level to business days.
func BaseTransitDays(zoneIndex int, serviceLevel string) int {
	if zoneIndex < 1 {
		zoneIndex = 1
	}
	switch strings.ToLower(strings.TrimSpace(serviceLevel)) {
	case "express", "priority", "overnight":
		if zoneIndex <= 3 {
			return 1
		}
		if zoneIndex <= 5 {
			return 2
		}
		return 3
	case "wholesale", "freight":
		return 3 + zoneIndex
	default: // ground / standard
		return 2 + zoneIndex
	}
}

// EstimateDays returns the promised business-day transit count.
func (s SLAEstimator) EstimateDays(zone Zone, serviceLevel string) int {
	days := BaseTransitDays(zone.Index, serviceLevel)
	if zone.TransitOffset > 0 && !isExpress(serviceLevel) {
		days += zone.TransitOffset
	}
	return days
}

func isExpress(serviceLevel string) bool {
	switch strings.ToLower(strings.TrimSpace(serviceLevel)) {
	case "express", "priority", "overnight":
		return true
	default:
		return false
	}
}

// PromisedDate returns the delivery date promised for a dispatch time. If the
// dispatch time is after the daily cutoff, the clock starts the next business
// day.
func (s SLAEstimator) PromisedDate(dispatchedAt time.Time, zone Zone, serviceLevel string) time.Time {
	loc := s.Location
	if loc == nil {
		loc = time.UTC
	}
	local := dispatchedAt.In(loc)
	start := local
	if local.Hour() >= s.CutoffHour {
		start = start.AddDate(0, 0, 1)
		start = nextBusinessDay(start, s.Holidays)
	} else if !isBusinessDay(local, s.Holidays) {
		start = nextBusinessDay(local, s.Holidays)
	}
	remaining := s.EstimateDays(zone, serviceLevel)
	current := start
	for remaining > 0 {
		current = current.AddDate(0, 0, 1)
		if isBusinessDay(current, s.Holidays) {
			remaining--
		}
	}
	return current
}

func isBusinessDay(day time.Time, holidays map[string]bool) bool {
	weekday := day.Weekday()
	if weekday == time.Saturday || weekday == time.Sunday {
		return false
	}
	if holidays != nil && holidays[day.Format("2006-01-02")] {
		return false
	}
	return true
}

func nextBusinessDay(day time.Time, holidays map[string]bool) time.Time {
	current := day
	for !isBusinessDay(current, holidays) {
		current = current.AddDate(0, 0, 1)
	}
	return current
}

// Window returns the human-readable delivery window ("2-3 business days") for
// a zone and service level. A zero transit estimate yields "same day".
func (s SLAEstimator) Window(zone Zone, serviceLevel string) string {
	days := s.EstimateDays(zone, serviceLevel)
	if days <= 0 {
		return "same day"
	}
	if days == 1 {
		return "1 business day"
	}
	return itoa(days) + " business days"
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [20]byte
	pos := len(digits)
	for value > 0 {
		pos--
		digits[pos] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		pos--
		digits[pos] = '-'
	}
	return string(digits[pos:])
}
