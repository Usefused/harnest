// Package work parses 5-field UTC cron expressions for scheduled background execution.
package work

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSchedule represents a parsed 5-field UTC cron expression (minute hour dom month dow).
type CronSchedule struct {
	expr   string
	minute map[int]bool
	hour   map[int]bool
	dom    map[int]bool
	month  map[int]bool
	dow    map[int]bool
}

// ParseCron parses a standard 5-field UTC cron expression supporting *, values, ranges, steps, and lists.
func ParseCron(expr string) (*CronSchedule, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	// Enforce the standard 5-field UTC cron format.
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression %q must have exactly 5 fields", expr)
	}
	minute, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return nil, fmt.Errorf("cron minute %q: %w", fields[0], err)
	}
	hour, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return nil, fmt.Errorf("cron hour %q: %w", fields[1], err)
	}
	dom, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-month %q: %w", fields[2], err)
	}
	month, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return nil, fmt.Errorf("cron month %q: %w", fields[3], err)
	}
	dow, err := parseCronField(fields[4], 0, 6, true)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-week %q: %w", fields[4], err)
	}
	return &CronSchedule{
		expr:   strings.TrimSpace(expr),
		minute: minute,
		hour:   hour,
		dom:    dom,
		month:  month,
		dow:    dow,
	}, nil
}

// String returns the original normalized cron expression string.
func (c *CronSchedule) String() string {
	return c.expr
}

// Matches reports whether t (evaluated in UTC) matches all five fields of the schedule.
func (c *CronSchedule) Matches(t time.Time) bool {
	utc := t.UTC()
	return c.minute[utc.Minute()] &&
		c.hour[utc.Hour()] &&
		c.dom[utc.Day()] &&
		c.month[int(utc.Month())] &&
		c.dow[int(utc.Weekday())]
}

// parseCronField parses a comma-separated list of cron segments into a matched value set.
func parseCronField(field string, minVal, maxVal int, allowSevenAsSunday bool) (map[int]bool, error) {
	out := make(map[int]bool)
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return nil, fmt.Errorf("empty list segment")
		}
		if err := parseCronSegment(part, minVal, maxVal, allowSevenAsSunday, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// parseCronSegment handles a single wildcard, step, range, or exact numeric value.
func parseCronSegment(seg string, minVal, maxVal int, allowSevenAsSunday bool, out map[int]bool) error {
	step := 1
	base := seg
	if strings.Contains(seg, "/") {
		var err error
		base, step, err = splitCronStep(seg)
		if err != nil {
			return err
		}
	}
	start, end, err := parseCronBounds(base, minVal, maxVal, allowSevenAsSunday)
	if err != nil {
		return err
	}
	for v := start; v <= end; v += step {
		out[normalizeWeekday(v, allowSevenAsSunday)] = true
	}
	return nil
}

// splitCronStep splits "base/step" and validates that step is a positive integer.
func splitCronStep(seg string) (string, int, error) {
	halves := strings.Split(seg, "/")
	if len(halves) != 2 {
		return "", 0, fmt.Errorf("invalid step syntax %q", seg)
	}
	step, err := strconv.Atoi(halves[1])
	if err != nil || step <= 0 {
		return "", 0, fmt.Errorf("invalid step value %q", halves[1])
	}
	return halves[0], step, nil
}

// parseCronBounds parses "*", "start-end", or a single integer within [minVal, maxVal].
func parseCronBounds(base string, minVal, maxVal int, allowSevenAsSunday bool) (int, int, error) {
	if base == "*" {
		return minVal, maxVal, nil
	}
	if strings.Contains(base, "-") {
		return parseCronRange(base, minVal, maxVal, allowSevenAsSunday)
	}
	v, err := parseCronNumber(base, minVal, maxVal, allowSevenAsSunday)
	if err != nil {
		return 0, 0, err
	}
	return v, v, nil
}

// parseCronRange parses an inclusive numeric range "start-end".
func parseCronRange(base string, minVal, maxVal int, allowSevenAsSunday bool) (int, int, error) {
	halves := strings.Split(base, "-")
	if len(halves) != 2 {
		return 0, 0, fmt.Errorf("invalid range %q", base)
	}
	start, err := parseCronNumber(halves[0], minVal, maxVal, allowSevenAsSunday)
	if err != nil {
		return 0, 0, err
	}
	end, err := parseCronNumber(halves[1], minVal, maxVal, allowSevenAsSunday)
	if err != nil {
		return 0, 0, err
	}
	if start > end {
		return 0, 0, fmt.Errorf("range start %d exceeds end %d", start, end)
	}
	return start, end, nil
}

// parseCronNumber parses and bounds-checks a single cron field integer.
func parseCronNumber(raw string, minVal, maxVal int, allowSevenAsSunday bool) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", raw)
	}
	// Accept 7 as Sunday alias in day-of-week fields.
	if allowSevenAsSunday && v == 7 {
		return 7, nil
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", v, minVal, maxVal)
	}
	return v, nil
}

// normalizeWeekday maps Sunday alias 7 back to 0 to match time.Weekday values.
func normalizeWeekday(v int, allowSevenAsSunday bool) int {
	if allowSevenAsSunday && v == 7 {
		return 0
	}
	return v
}
