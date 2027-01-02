// Package assets tests v0.5.1 quota defaults, magic-byte sniffing, MIME spoofing rejection, media caps, PDF pages, and Stat/URL/HasLeases.
package assets

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestDefaultQuotaConstantsMatchV051 confirms defaults are 10 MiB per asset and 100 MiB total.
func TestDefaultQuotaConstantsMatchV051(t *testing.T) {
	if DefaultMaxAssetBytes != 10<<20 {
		t.Fatalf("expected 10 MiB DefaultMaxAssetBytes, got %d", DefaultMaxAssetBytes)
	}
	if DefaultMaxTotalBytes != 100<<20 {
		t.Fatalf("expected 100 MiB DefaultMaxTotalBytes, got %d", DefaultMaxTotalBytes)
	}
}

// TestInspectAssetMagicBytesAndCaps verifies PNG/PDF/WAV/MP4 sniffing, spoofing rejection, 16M pixel cap, and 5-min duration cap.
func TestInspectAssetMagicBytesAndCaps(t *testing.T) {
	verifyImageAndSpoofChecks(t)
	verifyPDFAndAVDurationChecks(t)
}

// verifyImageAndSpoofChecks verifies PNG sniffing, MIME spoofing rejection, and 16M pixel cap.
func verifyImageAndSpoofChecks(t *testing.T) {
	t.Helper()
	png := buildTestPNG(100, 50)
	meta, mime, err := InspectAsset(png, "application/octet-stream")
	if err != nil || mime != "image/png" || meta.Width != 100 || meta.Height != 50 {
		t.Fatalf("sniff PNG failed: meta=%+v mime=%q err=%v", meta, mime, err)
	}
	if _, _, err := InspectAsset(png, "image/jpeg"); err == nil {
		t.Fatalf("expected MIME spoof rejection for PNG declared as image/jpeg")
	}
	if _, _, err := InspectAsset([]byte("not a png file"), "image/png"); err == nil {
		t.Fatalf("expected MIME spoof rejection for fake PNG bytes")
	}
	if _, _, err := InspectAsset(buildTestPNG(5000, 4000), "image/png"); err == nil {
		t.Fatalf("expected pixel cap rejection for 20M pixel PNG")
	}
}

// verifyPDFAndAVDurationChecks verifies PDF leaf page counting and 5-minute WAV/MP4 duration caps.
func verifyPDFAndAVDurationChecks(t *testing.T) {
	t.Helper()
	pdf := []byte("%PDF-1.4\n<< /Type /Pages /Count 2 >>\n<< /Type /Page >>\n<< /Type /Page >>\n")
	pdfMeta, pdfMime, err := InspectAsset(pdf, "application/pdf")
	if err != nil || pdfMime != "application/pdf" || pdfMeta.PageCount != 2 {
		t.Fatalf("inspect PDF failed: meta=%+v mime=%q err=%v", pdfMeta, pdfMime, err)
	}
	if _, _, err := InspectAsset(buildTestWAV(1000, 10000), "audio/wav"); err != nil {
		t.Fatalf("expected 10s WAV accepted, got %v", err)
	}
	if _, _, err := InspectAsset(buildTestWAV(1000, 301000), "audio/wav"); err == nil {
		t.Fatalf("expected 301s WAV rejected by 5-min duration cap")
	}
	if _, _, err := InspectAsset(buildTestMP4(1000, 60000), "video/mp4"); err != nil {
		t.Fatalf("expected 60s MP4 accepted, got %v", err)
	}
	if _, _, err := InspectAsset(buildTestMP4(1000, 305000), "video/mp4"); err == nil {
		t.Fatalf("expected 305s MP4 rejected by 5-min duration cap")
	}
}

// TestAssetStatURLAndFilesystemHasLeases verifies Stat, URL, and HasLeases on both memory and filesystem stores.
func TestAssetStatURLAndFilesystemHasLeases(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryAssetStore(Config{})
	verifyStatURLAndLease(t, ctx, mem, mem.HasLeases)

	fs, err := NewFilesystemAssetStore(t.TempDir(), Config{})
	if err != nil {
		t.Fatalf("NewFilesystemAssetStore: %v", err)
	}
	verifyStatURLAndLease(t, ctx, fs, fs.HasLeases)
}

// statURLStore captures the extended Stat/URL/lease methods shared by MemoryAssetStore and FilesystemAssetStore.
type statURLStore interface {
	contract.AssetStore
	Stat(ctx context.Context, assetID string) (*contract.AssetRecord, error)
	URL(ctx context.Context, assetID string) (string, error)
	BindLease(ctx context.Context, assetID, leaseID string) error
	ReleaseLease(ctx context.Context, leaseID string) error
}

// verifyStatURLAndLease exercises Stat (without bytes), URL generation, and lease lifecycle.
func verifyStatURLAndLease(t *testing.T, ctx context.Context, st statURLStore, hasLeases func(string) bool) {
	t.Helper()
	rec, err := st.Put(ctx, contract.AssetPutRequest{ID: "asset1", SessionID: "s9", MimeType: "text/plain", Data: []byte("hello")})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	assertStatAndURL(t, ctx, st, rec.ID)
	assertLeaseRoundTrip(t, ctx, st, rec.ID, hasLeases)
}

// assertStatAndURL verifies Stat omits bytes and URL returns the canonical session path.
func assertStatAndURL(t *testing.T, ctx context.Context, st statURLStore, assetID string) {
	t.Helper()
	stat, err := st.Stat(ctx, assetID)
	if err != nil || stat == nil || stat.SizeBytes != 5 || stat.Data != nil {
		t.Fatalf("unexpected Stat: %+v err=%v", stat, err)
	}
	u, err := st.URL(ctx, assetID)
	if err != nil || u != "/sessions/s9/assets/asset1" {
		t.Fatalf("unexpected URL: %q err=%v", u, err)
	}
}

// assertLeaseRoundTrip verifies BindLease sets HasLeases and ReleaseLease clears it.
func assertLeaseRoundTrip(t *testing.T, ctx context.Context, st statURLStore, assetID string, hasLeases func(string) bool) {
	t.Helper()
	if err := st.BindLease(ctx, assetID, "inv-1"); err != nil {
		t.Fatalf("BindLease: %v", err)
	}
	if !hasLeases(assetID) {
		t.Fatalf("expected HasLeases true after bind")
	}
	if err := st.ReleaseLease(ctx, "inv-1"); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if hasLeases(assetID) {
		t.Fatalf("expected HasLeases false after release")
	}
}

// buildTestPNG creates a minimal valid PNG header with the requested width and height.
func buildTestPNG(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write(pngSignature)
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	buf.WriteString("IHDR")
	_ = binary.Write(&buf, binary.BigEndian, w)
	_ = binary.Write(&buf, binary.BigEndian, h)
	buf.Write([]byte{8, 2, 0, 0, 0, 0, 0, 0, 0})
	return buf.Bytes()
}

// buildTestWAV creates a minimal RIFF/WAVE header reporting byteRate and dataSize without allocating full audio bytes.
func buildTestWAV(byteRate, dataSize uint32) []byte {
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	buf.Write([]byte{1, 0, 1, 0})
	_ = binary.Write(&buf, binary.LittleEndian, byteRate)
	_ = binary.Write(&buf, binary.LittleEndian, byteRate)
	buf.Write([]byte{1, 0, 8, 0})
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataSize)
	return buf.Bytes()
}

// buildTestMP4 creates a minimal ftyp + moov/mvhd MP4 header with the specified timescale and duration.
func buildTestMP4(timescale, duration uint32) []byte {
	var mvhd bytes.Buffer
	_ = binary.Write(&mvhd, binary.BigEndian, uint32(28))
	mvhd.WriteString("mvhd")
	mvhd.Write(make([]byte, 12))
	_ = binary.Write(&mvhd, binary.BigEndian, timescale)
	_ = binary.Write(&mvhd, binary.BigEndian, duration)

	var moov bytes.Buffer
	_ = binary.Write(&moov, binary.BigEndian, uint32(8+mvhd.Len()))
	moov.WriteString("moov")
	moov.Write(mvhd.Bytes())

	var out bytes.Buffer
	_ = binary.Write(&out, binary.BigEndian, uint32(16))
	out.WriteString("ftypisom")
	out.Write(make([]byte, 4))
	out.Write(moov.Bytes())
	return out.Bytes()
}
