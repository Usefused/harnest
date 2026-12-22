// Package assets tests bounded CSV projections and owner checks for uploaded and inline tables.
package assets

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestCSVProjection reads only selected columns, including quoted commas, newlines, BOM and escaped quotes.
func TestCSVProjection(t *testing.T) {
	data := []byte("\xef\xbb\xbfname,units,note\r\n\"Pine, East\",17,private-cell\r\n\"a\"\"b\nc\",4,also-private\r\n")
	ctx := context.Background()
	header, err := (CSVQuery{}).page(ctx, data)
	// A header request must never disclose sample cells.
	if err != nil || header != `{"headers_only":["name","units","note"],"total_rows":2}` {
		t.Fatal("header read leaked rows or lost field names", err)
	}
	page, err := (CSVQuery{Columns: []int{2, 1}}).page(ctx, data)
	// The model sees a structured projection, preserving both order and field boundaries.
	if err != nil || page != `{"columns":["units","name"],"rows":[["17","Pine, East"],["4","a\"b\nc"]],"total_rows":2}` {
		t.Fatal("unexpected column projection", err)
	}
}

// TestCSVPageBoundaries proves row and byte limits expose an explicit continuation without dropping a row.
func TestCSVPageBoundaries(t *testing.T) {
	// The byte-limited case uses two rows which fit individually but cannot share a page.
	for _, limit := range [][2]int{{8, maxCSVRows}, {maxCSVPageBytes / 2, 1}} {
		size, count := limit[0], limit[1]
		data := []byte("id\n" + strings.Repeat(strings.Repeat("x", size)+"\n", count) + strings.Repeat("y", size) + "last\n")
		q := CSVQuery{Columns: []int{1}}
		raw, err := q.page(context.Background(), data)
		// Reject a failed first read separately from invalid page metadata.
		if err != nil {
			t.Fatal(err)
		}
		q.Offset = checkedNextOffset(t, raw, count)
		next, err := q.page(context.Background(), data)
		// The final record must appear exactly once with no further cursor.
		if err != nil || !strings.Contains(next, `last"`) || strings.Contains(next, "next_offset") {
			t.Fatal("unreadable final row", err)
		}
	}
}

// checkedNextOffset verifies that row count, page limit and continuation agree.
func checkedNextOffset(t *testing.T, raw string, count int) int {
	t.Helper()
	var page csvPage
	// Never silently truncate an analysis or send an oversized prompt.
	if len(raw) > maxCSVPageBytes || json.Unmarshal([]byte(raw), &page) != nil || page.NextOffset == nil || *page.NextOffset != count || page.TotalRows != count+1 || len(page.Rows) != count {
		t.Fatal("missing or inaccurate page boundary")
	}
	return *page.NextOffset
}

// TestCSVInvalidInput reports only constant diagnostics and never exposes a partial table.
func TestCSVInvalidInput(t *testing.T) {
	cases := []struct {
		data string
		q    CSVQuery
	}{
		{"private\n\xff", CSVQuery{}},
		{"private\n\x00", CSVQuery{}},
		{"private,id\nbad", CSVQuery{}},
		{"private\n\"missing", CSVQuery{}},
		{strings.Repeat(",", maxCSVColumns), CSVQuery{}},
		{strings.Repeat("p", maxCSVRecordBytes+1), CSVQuery{}},
		{"private\n" + strings.Repeat("z", maxCSVPageBytes), CSVQuery{Columns: []int{1}}},
		{"private\n1", CSVQuery{Columns: []int{0}}},
		{"private\n1", CSVQuery{Columns: []int{2}}},
		{"private\n1", CSVQuery{Columns: []int{1, 1}}},
		{"private\n1", CSVQuery{Offset: -1}},
		{"private\n1", CSVQuery{SumColumn: 2}},
		{"private\n1", CSVQuery{GroupBy: 1}},
		{"private\n=SUM(1)", CSVQuery{SumColumn: 1}},
		{"private\n1e999999", CSVQuery{SumColumn: 1}},
		{"private\n" + strings.Repeat("x\n", maxCSVRows+1) + "malformed,row", CSVQuery{Columns: []int{1}}},
	}
	// Even an invalid row past the first page invalidates a reported total.
	for i, tc := range cases {
		got, err := tc.q.page(context.Background(), []byte(tc.data))
		// Never include cell fragments in tool errors.
		if err == nil || got != "" || strings.Contains(err.Error(), "private") {
			t.Fatalf("unsafe CSV error at case %d", i)
		}
	}
}

// TestCSVGroupedTotals reproduces the live ranking mistake without sending all numeric cells.
func TestCSVGroupedTotals(t *testing.T) {
	data := []byte("branch,units,note\n\"Pine, East\",19,private\nHarbor,38,private\n\"Pine, East\",33,private\nLake,42,private\nHarbor,9,private\n")
	q := CSVQuery{SumColumn: 2, GroupBy: 1}
	got, err := q.page(context.Background(), data)
	want := `{"total_rows":5,"sum":141,"groups":[{"value":"Pine, East","sum":52},{"value":"Harbor","sum":47},{"value":"Lake","sum":42}]}`
	// The highest individual row belongs to Lake, while Pine leads after grouping.
	if err != nil || got != want {
		t.Fatal("incorrect ranking or unrequested cells in aggregate", err)
	}
}

// TestCSVDecimalTotals checks decimal arithmetic over the whole file even when the selected page starts later.
func TestCSVDecimalTotals(t *testing.T) {
	data := []byte("name,amount\nfirst,0.10\nsecond,0.2\nthird,-01.00\nlast,009\n")
	q := CSVQuery{Columns: []int{1}, Offset: 3, SumColumn: 2}
	got, err := q.page(context.Background(), data)
	// Never round to a binary float or sum only the rows on this page.
	if err != nil || got != `{"columns":["name"],"rows":[["last"]],"total_rows":4,"sum":8.30}` {
		t.Fatal("decimal total or row projection incorrect", err)
	}
}

// TestCSVScopedRead checks ownership on every read even when the file was already validated.
func TestCSVScopedRead(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryAssetStore(Config{})
	rec, err := store.Put(ctx, contract.AssetPutRequest{SessionID: "s", UserID: "u", Filename: "orders.CSV", MimeType: "application/octet-stream", Data: []byte("name\nfruit\n")})
	// Use a generic browser upload to exercise the filename fallback.
	if err != nil {
		t.Fatal(err)
	}
	q := CSVQuery{AssetID: rec.ID, Columns: []int{1}}
	result, err := ReadCSV(ctx, store, "s", "u", q)
	// An authorized lookup must succeed with the same query denied below.
	if err != nil || !strings.Contains(result, "fruit") {
		t.Fatal("owner could not read table", err)
	}
	for _, scope := range [][2]string{{"other", "u"}, {"s", "other"}} {
		// Session and principal checks must be independent.
		if _, err := ReadCSV(ctx, store, scope[0], scope[1], q); !errors.Is(err, ErrNotFound) {
			t.Fatal("foreign CSV read")
		}
	}
}

type pageCountingStore struct {
	*MemoryAssetStore
	size  int
	count int
}

// Get measures bytes returned by the ordinary memory store.
func (s *pageCountingStore) Get(ctx context.Context, id string) (*contract.AssetRecord, error) {
	rec, err := s.MemoryAssetStore.Get(ctx, id)
	// Only successful lookups contribute bytes.
	if rec != nil {
		s.size += len(rec.Data)
		s.count++
	}
	return rec, err
}

// TestCSVPageIndex follows each returned offset and accounts for retrieval work.
func TestCSVPageIndex(t *testing.T) {
	ctx := context.Background()
	mem := &pageCountingStore{MemoryAssetStore: NewMemoryAssetStore(Config{})}
	data := []byte("code,amount\n" + strings.Repeat("abc,100\n", 10000))
	rec, err := mem.Put(ctx, contract.AssetPutRequest{SessionID: "s", UserID: "u", MimeType: "text/csv", Data: data})
	// Refuse to benchmark a failed upload.
	if err != nil {
		t.Fatal(err)
	}
	q := CSVQuery{AssetID: rec.ID, Columns: []int{1}}
	reader := CSVReader{Store: mem}
	rows := 0
	for i := 0; i < 100; i++ {
		raw, err := reader.Read(ctx, "s", "u", q)
		// A page failure invalidates the measurement.
		if err != nil {
			t.Fatal(err)
		}
		var page csvPage
		// Verify the user-visible response.
		if err = json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatal(err)
		}
		rows += len(page.Rows)
		// Follow pagination exactly as documented to the model.
		if page.NextOffset == nil {
			break
		}
		q.Offset = *page.NextOffset
	}
	// Measure performance only when the reader returned the whole table.
	if rows != 10000 || mem.count != 1 || mem.size != len(data) {
		t.Fatalf("rows=%d fileBytes=%d reads=%d bytesFetched=%d", rows, len(data), mem.count, mem.size)
	}
	t.Logf("rows=%d fileBytes=%d reads=%d bytesFetched=%d", rows, len(data), mem.count, mem.size)
	// A cached table may never override ownership checks.
	if _, err := reader.Read(ctx, "s", "other", q); !errors.Is(err, ErrNotFound) {
		t.Fatal("reader returned a private page for another user")
	}
}

// TestCSVPageInvalidation revalidates overwritten, removed and malformed tables.
func TestCSVPageInvalidation(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryAssetStore(Config{})
	r := CSVReader{Store: mem}
	req := contract.AssetPutRequest{ID: "file", SessionID: "s", UserID: "u", MimeType: "text/csv"}
	q := CSVQuery{AssetID: req.ID, Columns: []int{1}, Offset: maxCSVRows}
	for _, last := range []string{"one", "two"} {
		req.Data = []byte("\xef\xbb\xbfid,price\r\n" + strings.Repeat("\"x\ny\",1\r\n", maxCSVRows) + last + ",2\n")
		// Same-size updates must invalidate the previous file version.
		if _, err := mem.Put(ctx, req); err != nil {
			t.Fatal(err)
		}
		raw, err := r.Read(ctx, "s", "u", q)
		// Byte offsets must refer to logical records, including multiline cells.
		if err != nil || !strings.Contains(raw, last) {
			t.Fatalf("page=%s err=%v", raw, err)
		}
	}
	// Deletion must revoke the current version during the same invocation.
	if err := mem.Delete(ctx, req.ID); err != nil {
		t.Fatal(err)
	}
	// A successful previous page must never bypass revocation.
	if _, err := r.Read(ctx, "s", "u", q); !errors.Is(err, ErrNotFound) {
		t.Fatal("reader reused a deleted file")
	}
}
