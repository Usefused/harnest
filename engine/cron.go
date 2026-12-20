// Validates the shared five-column UTC cron schedule grammar used by CLI scaffolding and bundles.
package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// compiledCronFieldLimits bounds minute, hour, day-of-month, month, and day-of-week columns.
var compiledCronFieldLimits = [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}

// ValidateCronSchedule validates the shared numeric five-column UTC contract.
// CLI scaffolding uses the same parser as runtime schedule validation.
func ValidateCronSchedule(schedule string) error {
	// Reject empty schedules and leading/trailing whitespace so stored expressions stay canonical.
	if schedule == "" || schedule != strings.TrimSpace(schedule) {
		return fmt.Errorf("must be non-empty text without outer whitespace")
	}
	fields := strings.Fields(schedule)
	// Enforce the standard five-column cron layout (minute hour dom month dow).
	if len(fields) != len(compiledCronFieldLimits) {
		return fmt.Errorf("must contain exactly five columns")
	}
	for index, field := range fields {
		// Validate each column against its allowed numeric bounds.
		if err := validateCronField(field, compiledCronFieldLimits[index]); err != nil {
			return err
		}
	}
	return nil
}

// validateCronField accepts comma-separated values from one cron column.
func validateCronField(field string, limits [2]int) error {
	parts := strings.Split(field, ",")
	for _, part := range parts {
		// Reject empty comma-separated items such as "1,,2".
		if part == "" {
			return fmt.Errorf("invalid cron field %q", field)
		}
		if err := validateCronFieldPart(part, limits); err != nil {
			return err
		}
	}
	return nil
}

// validateCronFieldPart accepts a wildcard, integer, or ascending range with an optional positive step.
func validateCronFieldPart(value string, limits [2]int) error {
	base, err := cronBase(value)
	if err != nil {
		return err
	}
	// Wildcard expressions satisfy every valid column range once the step is checked.
	if base == "*" {
		return nil
	}
	lower, upper, err := cronRange(base, value)
	if err != nil {
		return err
	}
	// Enforce ascending numeric bounds inside the column's legal limits.
	if lower < limits[0] || lower > upper || upper > limits[1] {
		return fmt.Errorf("cron field component is out of range: %q", value)
	}
	return nil
}

// cronBase validates an optional step suffix and returns its range or wildcard component.
func cronBase(value string) (string, error) {
	base, step, stepped := strings.Cut(value, "/")
	// Return unmodified values when no step divisor is present.
	if !stepped {
		return base, nil
	}
	stepValue, valid := cronInteger(step)
	// Reject nested slashes, non-numeric steps, and non-positive steps.
	if strings.Contains(step, "/") || !valid || stepValue < 1 {
		return "", fmt.Errorf("invalid cron step %q", value)
	}
	return base, nil
}

// cronRange parses one integer or ascending range after step removal.
func cronRange(base, original string) (int, int, error) {
	start, end, ranged := strings.Cut(base, "-")
	lower, validStart := cronInteger(start)
	// Reject non-integer range starts or scalar values.
	if !validStart {
		return 0, 0, fmt.Errorf("invalid cron field component %q", original)
	}
	// Treat single integers as degenerate [n, n] ranges.
	if !ranged {
		return lower, lower, nil
	}
	upper, validEnd := cronInteger(end)
	// Reject non-integer or chained range endpoints such as "1-2-3".
	if !validEnd || strings.Contains(end, "-") {
		return 0, 0, fmt.Errorf("invalid cron field component %q", original)
	}
	return lower, upper, nil
}

// cronInteger accepts ASCII digits only because schedulers do not parse Unicode decimal runes.
func cronInteger(value string) (int, bool) {
	if value == "" {
		return 0, false
	}
	for _, character := range value {
		// Reject any byte outside ASCII '0'..'9'.
		if character < '0' || character > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.Atoi(value)
	return parsed, err == nil
}
