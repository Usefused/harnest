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
	"sync"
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

// ReadCSV performs one independent selection without retaining private bytes across invocations.
func ReadCSV(ctx context.Context, store contract.AssetStore, sessionID, userID string, q CSVQuery) (string, error) {
	return (&CSVReader{Store: store}).Read(ctx, sessionID, userID, q)
}

// CSVReader keeps at most one validated attachment for the lifetime of a single tool binding.
type CSVReader struct {
	Store contract.AssetStore
	mu    sync.Mutex
	table *csvTable
}

// Read verifies ownership and version before every page, including temporary inline files.
func (r *CSVReader) Read(ctx context.Context, sessionID, userID string, q CSVQuery) (string, error) {
	store := r.Store
	// Prefer the private invocation store when the ID represents an inline file.
	if files, _ := ctx.Value(toolFileKey{}).(*MemoryAssetStore); files != nil {
		if rec, _ := files.Stat(ctx, q.AssetID); rec != nil {
			store = files
		}
	}
	table, err := r.load(ctx, store, sessionID, userID, q.AssetID)
	// Never disclose partial results or backend errors for a missing attachment.
	if err != nil {
		return "", err
	}
	return table.page(ctx, q)
}

// load shares the initial validation across concurrent readers of the same immutable version.
func (r *CSVReader) load(ctx context.Context, store contract.AssetStore, sessionID, userID, id string) (*csvTable, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Only stores that support versioned metadata lookups can safely reuse a table.
	if stat, ok := store.(interface {
		Stat(context.Context, string) (*contract.AssetRecord, error)
	}); ok && r.table != nil && r.table.file.ID == id {
		current, err := stat.Stat(ctx, id)
		// A removed or reassigned asset immediately loses access to all pages.
		if err != nil || !current.OwnedBy(sessionID, userID) {
			r.table = nil
			return nil, ErrNotFound
		}
		// Reject a stale cache entry even for a same-size overwrite.
		if r.table.matches(current) {
			return r.table, nil
		}
	}
	rec, err := loadAttachment(ctx, store, id, sessionID, userID)
	// Arbitrary files cannot become CSV inputs just by changing a tool argument.
	if err != nil || !IsCSV(rec.MimeType, rec.Filename) {
		return nil, ErrNotFound
	}
	r.table, err = indexCSV(ctx, rec)
	return r.table, err
}

// csvTable stores a byte position every page of records, including quoted multiline records.
type csvTable struct {
	file    *contract.AssetRecord
	header  []string
	offsets []int64
	rows    int
}

// matches requires an actual version identifier as well as matching ownership and type.
func (t *csvTable) matches(rec *contract.AssetRecord) bool {
	f := t.file
	return !f.CreatedAt.IsZero() && rec.CreatedAt.Equal(f.CreatedAt) && rec.OwnedBy(f.SessionID, f.UserID) &&
		rec.SizeBytes == f.SizeBytes && rec.MimeType == f.MimeType && rec.Filename == f.Filename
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

// indexCSV validates the entire file before any header, page or total can be returned.
func indexCSV(ctx context.Context, rec *contract.AssetRecord) (*csvTable, error) {
	data := bytes.TrimPrefix(rec.Data, []byte("\xef\xbb\xbf"))
	// Exclude binary spreadsheets and invalid encodings even when a filename suggests CSV.
	if !boundedCSV(data) {
		return nil, errInvalidCSV
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.ReuseRecord = true
	header, err := reader.Read()
	// Even a header-only query requires a well-formed header.
	if err != nil {
		return nil, errInvalidCSV
	}
	table := &csvTable{file: rec, header: append([]string(nil), header...)}
	for {
		// Bound the cost of a cancelled call during full-file validation.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Offsets refer to original bytes, including any leading BOM.
		if table.rows%maxCSVRows == 0 {
			table.offsets = append(table.offsets, reader.InputOffset()+int64(len(rec.Data)-len(data)))
		}
		_, err := reader.Read()
		// Publish the table only after a clean end of file.
		if err == io.EOF {
			return table, nil
		}
		// Hide parser diagnostics containing private input.
		if err != nil {
			return nil, errInvalidCSV
		}
		table.rows++
	}
}

// page reads a standalone byte slice with the same validation as uploaded assets.
func (q CSVQuery) page(ctx context.Context, data []byte) (string, error) {
	table, err := indexCSV(ctx, &contract.AssetRecord{Data: data})
	// Never present a valid prefix from a malformed table.
	if err != nil {
		return "", err
	}
	return table.page(ctx, q)
}

// page starts projections near their selected offset while aggregates always span the full file.
func (t *csvTable) page(ctx context.Context, q CSVQuery) (string, error) {
	header := t.header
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
		result.Headers = header
		result.TotalRows = t.rows
		return result.encode()
	}
	index := 0
	// Whole-table aggregates need every record regardless of the requested page.
	if q.SumColumn == 0 {
		index = min(q.Offset, t.rows) / maxCSVRows
	}
	result.TotalRows = index * maxCSVRows
	reader := csv.NewReader(bytes.NewReader(t.file.Data[t.offsets[index]:]))
	reader.ReuseRecord = true
	return q.readRows(ctx, reader, result, t.rows)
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
func (q CSVQuery) readRows(ctx context.Context, reader *csv.Reader, result csvPage, totalRows int) (string, error) {
	var totals csvTotals
	header, _ := json.Marshal(result)
	remaining := maxCSVPageBytes - len(header) - 128
	// Leave room for the response envelope and pagination fields.
	if remaining < 0 {
		return "", errors.New("CSV header exceeds the model page limit")
	}
	// Stop once the page is full unless a whole-file total is requested.
	for result.TotalRows < totalRows && (q.SumColumn != 0 || result.NextOffset == nil) {
		// Honor cancellation while scanning the selected records.
		if err := ctx.Err(); err != nil {
			return "", err
		}
		record, err := reader.Read()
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
	result.TotalRows = totalRows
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
