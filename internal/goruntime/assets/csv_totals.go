// Package assets computes exact CSV totals and grouped sums without disclosing individual numeric cells.
package assets

import (
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"strings"
)

var csvDecimal = regexp.MustCompile(`^[+-]?[0-9]+([.][0-9]+)?$`)

// csvTotals accumulates a requested numeric column across every row, independent of row pagination.
type csvTotals struct {
	total      big.Rat
	scale      int
	groups     map[string]*big.Rat
	labelBytes int
}

// csvGroup reports one group without embedding untrusted cell values as JSON keys.
type csvGroup struct {
	Value string      `json:"value"`
	Sum   json.Number `json:"sum"`
}

// validateTotals checks each optional position against the header before reading any rows.
func (q CSVQuery) validateTotals(width int) error {
	// Zero means omitted. Grouping requires a numeric column to aggregate.
	if q.SumColumn < 0 || q.SumColumn > width || q.GroupBy < 0 || q.GroupBy > width || (q.GroupBy != 0 && q.SumColumn == 0) {
		return errors.New("invalid CSV sum or grouping column")
	}
	return nil
}

// add includes a complete decimal value or fails without returning a misleading partial sum.
func (s *csvTotals) add(q CSVQuery, row []string) error {
	// Plain projections perform no arithmetic and retain no grouping state.
	if q.SumColumn == 0 {
		return nil
	}
	text := strings.TrimSpace(row[q.SumColumn-1])
	// Reject exponents, formulas, currency and empty fields without reflecting the offending data.
	if len(text) > 64 || !csvDecimal.MatchString(text) {
		return errors.New("CSV sum requires plain decimal numbers in every row")
	}
	_, fraction, decimal := strings.Cut(text, ".")
	// Force decimal parsing of integer strings with leading zeros.
	if !decimal {
		text += ".0"
	}
	var n big.Rat
	// Fail closed if the numeric parser cannot represent a validated input.
	if _, ok := n.SetString(text); !ok {
		return errors.New("invalid decimal in CSV sum")
	}
	s.scale = max(s.scale, len(fraction))
	s.total.Add(&s.total, &n)
	// Avoid returning group labels unless the model explicitly requested a breakdown.
	if q.GroupBy == 0 {
		return nil
	}
	return s.addGroup(row[q.GroupBy-1], &n)
}

// addGroup retains only labels that can fit within the bounded response.
func (s *csvTotals) addGroup(key string, value *big.Rat) error {
	// Limit retained labels independently of the number of input rows.
	if s.groups == nil {
		s.groups = make(map[string]*big.Rat)
	}
	// Repeated values add no label storage.
	if s.groups[key] == nil {
		s.labelBytes += len(key)
		// Reject a high-cardinality grouping instead of silently dropping categories.
		if len(s.groups) >= maxCSVRows || s.labelBytes > maxCSVPageBytes {
			return errors.New("CSV grouping exceeds the result limit")
		}
		// Avoid retaining the CSV reader's entire record for a small label.
		s.groups[strings.Clone(key)] = new(big.Rat)
	}
	s.groups[key].Add(s.groups[key], value)
	return nil
}

// publish ranks groups by exact totals with stable label ordering for ties.
func (s *csvTotals) publish(page *csvPage) {
	page.Sum = json.Number(s.total.FloatString(s.scale))
	for key, total := range s.groups {
		page.Groups = append(page.Groups, csvGroup{Value: key, Sum: json.Number(total.FloatString(s.scale))})
	}
	// Present the highest summed group first even if a different row had the largest individual value.
	slices.SortFunc(page.Groups, func(a, b csvGroup) int {
		// Keep equal sums deterministic across randomized map iterations.
		if order := s.groups[b.Value].Cmp(s.groups[a.Value]); order != 0 {
			return order
		}
		return strings.Compare(a.Value, b.Value)
	})
}
