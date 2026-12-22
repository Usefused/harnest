// Package assets reads bounded column selections from validated, owner-scoped CSV files.
package assets

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Bound both the work per record and the data delivered in any one tool response.
const (
	maxCSVColumns     = 256
	maxCSVRows        = 200
	maxCSVPageBytes   = 32 << 10
	maxCSVRecordBytes = 1 << 20
)

var errInvalidCSV = errors.New("expected a UTF-8 CSV with a header and consistent column counts")

// IsCSV recognizes common browser MIME types without treating arbitrary text uploads as tables.
func IsCSV(mime, filename string) bool {
	// Browsers may send a generic content type or the spreadsheet association for .csv.
	switch mime {
	case "text/csv", "application/csv", "text/comma-separated-values":
		return true
	case unknownMediaType, "text/plain", "application/vnd.ms-excel":
		return strings.HasSuffix(strings.ToLower(filename), ".csv")
	default:
		return false
	}
}

// CSVQuery uses one-based columns and a zero-based row offset. Only selected raw fields are returned.
type CSVQuery struct {
	AssetID   string `json:"asset_id"`
	Columns   []int  `json:"columns"`
	Offset    int    `json:"offset"`
	SumColumn int    `json:"sum_column"`
	GroupBy   int    `json:"group_by"`
}

// ReadCSV rechecks ownership and file type on each tool read, including temporary inline uploads.
func ReadCSV(ctx context.Context, store contract.AssetStore, sessionID, userID string, q CSVQuery) (string, error) {
	rec := ToolFile(ctx, q.AssetID)
	// Temporary files never need to be copied into persistent session storage.
	if rec == nil {
		var err error
		rec, err = loadAttachment(ctx, store, q.AssetID, sessionID, userID)
		// Never return backend errors that may reveal other assets or paths.
		if err != nil {
			return "", ErrNotFound
		}
	}
	// Apply the same ownership and type checks if the asset changed after upload validation.
	if !rec.OwnedBy(sessionID, userID) || !IsCSV(rec.MimeType, rec.Filename) {
		return "", ErrNotFound
	}
	return q.page(ctx, rec.Data)
}

// csvPage is a model-only projection. TotalRows covers the entire parsed file, including unseen pages.
type csvPage struct {
	Headers    []string          `json:"headers_only,omitempty"`
	Columns    []string          `json:"columns,omitempty"`
	Rows       []json.RawMessage `json:"rows,omitempty"`
	TotalRows  int               `json:"total_rows"`
	NextOffset *int              `json:"next_offset,omitempty"`
	Sum        json.Number       `json:"sum,omitempty"`
	Groups     []csvGroup        `json:"groups,omitempty"`
}

// boundedCSV excludes binary spreadsheets and pathological text before allocating CSV fields.
func boundedCSV(data []byte) bool {
	return int64(len(data)) <= DefaultMaxAssetBytes && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 && boundedRecords(data)
}

// boundedRecords guards encoding/csv's field-index allocations before it checks column counts.
func boundedRecords(data []byte) bool {
	start, columns, quoted := 0, 1, false
	// Count only structural separators. Escaped double quotes toggle twice, leaving the state unchanged.
	for i, b := range data {
		// Track record width across quoted newlines. The standard reader still checks the grammar.
		switch b {
		case '"':
			quoted = !quoted
		case ',':
			// Restrict even a malformed record containing millions of empty fields.
			if !quoted {
				columns++
			}
		case '\n':
			// Only a record boundary resets the per-row allocation limit.
			if !quoted {
				start, columns = i+1, 1
			}
		}
		// Reject before the standard reader allocates offsets for every field.
		if columns > maxCSVColumns || i-start >= maxCSVRecordBytes {
			return false
		}
	}
	return true
}

// page validates the entire file so a malformed tail cannot silently corrupt a reported total.
func (q CSVQuery) page(ctx context.Context, data []byte) (string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	// Exclude binary spreadsheets and invalid encodings even when a filename suggests CSV.
	if !boundedCSV(data) {
		return "", errInvalidCSV
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.ReuseRecord = true
	header, err := reader.Read()
	// Require an actual header and a bounded number of fields before selecting columns.
	if err != nil {
		return "", errInvalidCSV
	}
	// Validate the aggregation even on a header-only CSV.
	if err := q.validateTotals(len(header)); err != nil {
		return "", err
	}
	columns, err := q.selectFields(header)
	// Invalid column requests must not fall back to returning every field.
	if err != nil {
		return "", err
	}
	result := csvPage{Columns: columns}
	// A header-only read discloses names, never sample data.
	if len(q.Columns) == 0 && q.SumColumn == 0 {
		result.Headers = append([]string(nil), header...)
	}
	return q.readRows(ctx, reader, result)
}

// selectFields projects fields in requested order without matching on potentially sensitive names.
func (q CSVQuery) selectFields(record []string) ([]string, error) {
	// Bound allocations and reject negative offsets before inspecting a single cell.
	if len(q.Columns) > maxCSVColumns || q.Offset < 0 {
		return nil, errors.New("invalid CSV column count or offset")
	}
	fields := make([]string, len(q.Columns))
	var used [maxCSVColumns]bool
	// Each number refers to a physical column, so duplicate or blank header names are safe.
	for i, col := range q.Columns {
		// Reject out-of-range positions, including zero-based guesses.
		if col < 1 || col > len(record) {
			return nil, errors.New("CSV column number outside the header range")
		}
		// Prevent a large cell from being expanded hundreds of times by a repeated index.
		if used[col-1] {
			return nil, errors.New("duplicate CSV column number")
		}
		used[col-1] = true
		fields[i] = record[col-1]
	}
	return fields, nil
}

// readRows computes totals over the full table while delivering only one bounded page of selected fields.
func (q CSVQuery) readRows(ctx context.Context, reader *csv.Reader, result csvPage) (string, error) {
	var totals csvTotals
	header, _ := json.Marshal(result)
	remaining := maxCSVPageBytes - len(header) - 128
	// Leave room for the response envelope and pagination fields.
	if remaining < 0 {
		return "", errors.New("CSV header exceeds the model page limit")
	}
	for {
		// Honor cancellation during scans even after the requested page fills.
		if err := ctx.Err(); err != nil {
			return "", err
		}
		record, err := reader.Read()
		// A clean EOF is the only successful end of a full scan.
		if err == io.EOF {
			break
		}
		// Parser diagnostics can include details about private input.
		if err != nil {
			return "", errInvalidCSV
		}
		result.TotalRows++
		// A paginated view must not change a requested sum or ranking.
		if err := totals.add(q, record); err != nil {
			return "", err
		}
		remaining, err = q.addRow(&result, record, remaining)
		// Never split or silently drop a single oversized record.
		if err != nil {
			return "", err
		}
	}
	// Only explicit aggregate queries may return numeric summaries and group labels.
	if q.SumColumn != 0 {
		totals.publish(&result)
	}
	return result.encode()
}

// encode enforces the page limit again after adding variable-length group names and totals.
func (page csvPage) encode() (string, error) {
	raw, err := json.Marshal(page)
	// Never disclose an unbounded grouping or slice a result in the middle of a record.
	if len(raw) > maxCSVPageBytes {
		return "", errors.New("CSV result too large, request fewer columns or groups")
	}
	return string(raw), err
}

// addRow emits a complete JSON row or leaves it for the next bounded page.
func (q CSVQuery) addRow(page *csvPage, record []string, remaining int) (int, error) {
	// Rows outside the page are counted but do not enter the model projection.
	if len(q.Columns) == 0 || page.TotalRows <= q.Offset || page.NextOffset != nil {
		return remaining, nil
	}
	fields, err := q.selectFields(record)
	// Never serialize an invalid selection as an empty row.
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(fields)
	// Do not return an incomplete row on serialization failure.
	if err != nil {
		return 0, err
	}
	// Budget the comma between rows and give the caller a precise next offset.
	if len(page.Rows) >= maxCSVRows || len(raw)+1 > remaining {
		// Returning an empty page with the same offset would cause unbounded retries.
		if len(page.Rows) == 0 {
			return 0, errors.New("CSV row exceeds the model page limit, select fewer columns")
		}
		next := q.Offset + len(page.Rows)
		page.NextOffset = &next
		return remaining, nil
	}
	page.Rows = append(page.Rows, raw)
	return remaining - len(raw) - 1, nil
}
