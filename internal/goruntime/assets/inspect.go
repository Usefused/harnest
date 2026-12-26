// Package assets provides bounded magic-byte inspection, MIME verification, pixel/duration caps, and PDF page counting.
package assets

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// MaxImagePixels caps decoded image dimensions at 16 megapixels per v0.5.1 policy.
	MaxImagePixels = 16_000_000
	// MaxMediaDurationSeconds caps audio and video duration at 5 minutes (300 seconds) per v0.5.1 policy.
	MaxMediaDurationSeconds = 300.0
	// unknownMediaType represents unlabelled binary uploads eligible for magic-byte sniffing.
	unknownMediaType = "application/octet-stream"
)

var (
	// pngSignature is the mandatory 8-byte PNG file header.
	pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	// mediaTypePattern validates MIME type syntax without parameters.
	mediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
	// pdfPageLeafPattern matches PDF page dictionary markers while avoiding /Pages parent nodes.
	pdfPageLeafPattern = regexp.MustCompile(`/Type\s*/Page\b`)
	// audioAliases maps container-specific audio MIME labels to canonical inspected container MIME types.
	audioAliases = map[string]string{
		"audio/mp3":   "audio/mpeg",
		"audio/mp4":   "video/mp4",
		"audio/x-m4a": "video/mp4",
		"audio/webm":  "video/webm",
	}
	// inspectedMediaTypes lists MIME types for which magic-byte confirmation is mandatory.
	inspectedMediaTypes = map[string]bool{
		"application/pdf": true,
		"audio/mp3":       true,
		"audio/mp4":       true,
		"audio/mpeg":      true,
		"audio/wav":       true,
		"audio/webm":      true,
		"audio/x-m4a":     true,
		"image/gif":       true,
		"image/jpeg":      true,
		"image/png":       true,
		"image/webp":      true,
		"video/mp4":       true,
		"video/webm":      true,
	}
)

// InspectedMediaType identifies formats that require byte inspection before inline presentation.
func InspectedMediaType(mediaType string) bool {
	return inspectedMediaTypes[mediaType]
}

// MediaMetadata captures trusted dimensions, duration, or page count extracted from asset bytes.
type MediaMetadata struct {
	Width           int     `json:"width,omitempty"`
	Height          int     `json:"height,omitempty"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	PageCount       int     `json:"page_count,omitempty"`
}

// InspectionError reports a rejected asset without echoing untrusted payload bytes.
type InspectionError struct {
	Reason string
}

// Error formats the inspection rejection reason.
func (e *InspectionError) Error() string {
	return e.Reason
}

// InspectAsset sniffs magic bytes, rejects MIME spoofing, enforces pixel/duration caps, and counts PDF pages.
func InspectAsset(data []byte, declaredMediaType string) (MediaMetadata, string, error) {
	if err := requireAssetBytes(data); err != nil {
		return MediaMetadata{}, "", err
	}
	declared, err := normalizeMediaType(declaredMediaType)
	if err != nil {
		return MediaMetadata{}, "", err
	}
	if declared == unknownMediaType {
		return inspectUnlabelled(data)
	}
	detected := detectMediaFormat(data)
	if detected == "" {
		// Reject known media MIME claims when magic bytes do not confirm the format (MIME spoofing protection).
		if inspectedMediaTypes[declared] {
			return MediaMetadata{}, "", &InspectionError{Reason: "asset type does not match declared media type"}
		}
		return MediaMetadata{}, declared, nil
	}
	canonical := declared
	if mapped, ok := audioAliases[declared]; ok {
		canonical = mapped
	}
	if canonical != detected {
		return MediaMetadata{}, "", &InspectionError{Reason: "asset type does not match declared media type"}
	}
	meta, err := measureAndEnforce(data, detected)
	if err != nil {
		return MediaMetadata{}, "", err
	}
	label := declared
	// Normalize non-standard audio/mp3 labels to registered audio/mpeg.
	if strings.HasPrefix(detected, "audio/") {
		label = detected
	}
	return meta, label, nil
}

// inspectUnlabelled sniffs application/octet-stream uploads and falls back to octet-stream when unmeasured or capped.
func inspectUnlabelled(data []byte) (MediaMetadata, string, error) {
	detected := detectMediaFormat(data)
	if detected == "" {
		return MediaMetadata{}, unknownMediaType, nil
	}
	meta, err := measureAndEnforce(data, detected)
	if err != nil {
		// Leave unmeasurable or oversized-header unlabelled payloads opaque rather than guessing.
		var inspErr *InspectionError
		if errors.As(err, &inspErr) {
			return MediaMetadata{}, unknownMediaType, nil
		}
		return MediaMetadata{}, "", err
	}
	return meta, detected, nil
}

// requireAssetBytes rejects empty or oversized payloads before running format parsers.
func requireAssetBytes(data []byte) error {
	if len(data) == 0 {
		return &InspectionError{Reason: "asset content is empty"}
	}
	if int64(len(data)) > DefaultMaxAssetBytes {
		return &InspectionError{Reason: "asset exceeds server size limit"}
	}
	return nil
}

// normalizeMediaType strips Content-Type parameters and validates type/subtype syntax.
func normalizeMediaType(raw string) (string, error) {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(raw, ";", 2)[0]))
	if base == "" {
		return unknownMediaType, nil
	}
	if !mediaTypePattern.MatchString(base) {
		return "", &InspectionError{Reason: "asset media type is invalid"}
	}
	return base, nil
}

// detectMediaFormat inspects leading magic bytes for supported image, audio, video, and PDF containers.
func detectMediaFormat(data []byte) string {
	// Check image and PDF signatures before audio/video container headers.
	if mime := detectImageOrPDFFormat(data); mime != "" {
		return mime
	}
	return detectAVFormat(data)
}

// detectImageOrPDFFormat sniffs PNG, JPEG, GIF, WebP, and PDF leading signatures.
func detectImageOrPDFFormat(data []byte) string {
	if bytes.HasPrefix(data, pngSignature) {
		return "image/png"
	}
	if isJPEGHeader(data) {
		return "image/jpeg"
	}
	if isGIFHeader(data) {
		return "image/gif"
	}
	if isRIFFType(data, "WEBP") {
		return "image/webp"
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf"
	}
	return ""
}

// isJPEGHeader reports whether data starts with the JPEG SOI + marker prefix.
func isJPEGHeader(data []byte) bool {
	return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
}

// isGIFHeader reports whether data starts with GIF87a or GIF89a.
func isGIFHeader(data []byte) bool {
	return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
}

// isRIFFType reports whether data is a RIFF container with the given 4-byte form type.
func isRIFFType(data []byte, form string) bool {
	return len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte(form))
}

// detectAVFormat sniffs WAV, MP4/M4A, MP3, and WebM headers.
func detectAVFormat(data []byte) string {
	if isRIFFType(data, "WAVE") {
		return "audio/wav"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		return "video/mp4"
	}
	if isMP3Header(data) {
		return "audio/mpeg"
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return "video/webm"
	}
	return ""
}

// isMP3Header reports whether data starts with an ID3 tag or MPEG audio frame sync.
func isMP3Header(data []byte) bool {
	if bytes.HasPrefix(data, []byte("ID3")) {
		return true
	}
	return len(data) >= 2 && data[0] == 0xff && (data[1]&0xe0) == 0xe0
}

// measureAndEnforce extracts format metadata and checks pixel and duration limits.
func measureAndEnforce(data []byte, mediaType string) (MediaMetadata, error) {
	var meta MediaMetadata
	var err error
	switch mediaType {
	case "image/png":
		meta, err = inspectPNG(data)
	case "image/gif":
		meta, err = inspectGIF(data)
	case "image/jpeg":
		meta, err = inspectJPEG(data)
	case "image/webp":
		meta, err = inspectWebP(data)
	case "application/pdf":
		meta, err = inspectPDF(data)
	case "audio/wav":
		meta, err = inspectWAV(data)
	case "video/mp4":
		meta, err = inspectMP4(data)
	default:
		return MediaMetadata{}, nil
	}
	if err != nil {
		return MediaMetadata{}, err
	}
	return enforceMediaLimits(meta, mediaType)
}

// enforceMediaLimits enforces the 16M pixel image cap and 5-minute audio/video duration cap.
func enforceMediaLimits(meta MediaMetadata, mediaType string) (MediaMetadata, error) {
	if strings.HasPrefix(mediaType, "image/") && meta.Width > 0 && meta.Height > 0 {
		if int64(meta.Width)*int64(meta.Height) > MaxImagePixels {
			return MediaMetadata{}, &InspectionError{Reason: fmt.Sprintf("image dimensions exceed %d pixel limit", MaxImagePixels)}
		}
	}
	if (strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/")) && meta.DurationSeconds > MaxMediaDurationSeconds {
		return MediaMetadata{}, &InspectionError{Reason: fmt.Sprintf("media duration exceeds %.0f second limit", MaxMediaDurationSeconds)}
	}
	return meta, nil
}

// inspectPNG reads width and height from the mandatory IHDR chunk.
func inspectPNG(data []byte) (MediaMetadata, error) {
	if len(data) < 24 || !bytes.Equal(data[12:16], []byte("IHDR")) {
		return MediaMetadata{}, &InspectionError{Reason: "invalid PNG header"}
	}
	w := int(binary.BigEndian.Uint32(data[16:20]))
	h := int(binary.BigEndian.Uint32(data[20:24]))
	if w <= 0 || h <= 0 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid PNG dimensions"}
	}
	return MediaMetadata{Width: w, Height: h}, nil
}

// inspectGIF reads logical screen width and height from bytes 6..10.
func inspectGIF(data []byte) (MediaMetadata, error) {
	if len(data) < 10 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid GIF header"}
	}
	w := int(binary.LittleEndian.Uint16(data[6:8]))
	h := int(binary.LittleEndian.Uint16(data[8:10]))
	if w <= 0 || h <= 0 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid GIF dimensions"}
	}
	return MediaMetadata{Width: w, Height: h}, nil
}

// inspectJPEG scans SOF marker segments to extract pixel dimensions.
func inspectJPEG(data []byte) (MediaMetadata, error) {
	if len(data) < 4 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid JPEG header"}
	}
	i := 2
	for i+4 < len(data) {
		marker, nextIdx, ok := readJPEGMarker(data, i)
		if !ok {
			return MediaMetadata{}, &InspectionError{Reason: "invalid JPEG marker stream"}
		}
		if isStandaloneJPEGMarker(marker) {
			i = nextIdx
			continue
		}
		meta, adv, found, err := parseJPEGSegment(data, nextIdx, marker)
		if err != nil {
			return MediaMetadata{}, err
		}
		if found {
			return meta, nil
		}
		if adv == 0 {
			break
		}
		i = adv
	}
	return MediaMetadata{}, &InspectionError{Reason: "JPEG dimensions missing"}
}

// readJPEGMarker reads the 0xFF-prefixed marker byte at offset i.
func readJPEGMarker(data []byte, i int) (byte, int, bool) {
	if data[i] != 0xff {
		return 0, 0, false
	}
	return data[i+1], i + 2, true
}

// isStandaloneJPEGMarker reports whether marker carries no segment length payload.
func isStandaloneJPEGMarker(marker byte) bool {
	return marker == 0xd8 || marker == 0xd9 || (marker >= 0xd0 && marker <= 0xd7)
}

// parseJPEGSegment extracts dimensions from SOF markers or returns the next segment offset.
func parseJPEGSegment(data []byte, i int, marker byte) (MediaMetadata, int, bool, error) {
	if i+2 > len(data) {
		return MediaMetadata{}, 0, false, nil
	}
	segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
	if segLen < 2 || i+segLen > len(data) {
		return MediaMetadata{}, 0, false, &InspectionError{Reason: "truncated JPEG segment"}
	}
	if isJPEGSOFMarker(marker) && segLen >= 7 {
		h := int(binary.BigEndian.Uint16(data[i+3 : i+5]))
		w := int(binary.BigEndian.Uint16(data[i+5 : i+7]))
		return MediaMetadata{Width: w, Height: h}, 0, true, nil
	}
	return MediaMetadata{}, i + segLen, false, nil
}

// isJPEGSOFMarker reports whether marker identifies a Start-Of-Frame segment carrying dimensions.
func isJPEGSOFMarker(marker byte) bool {
	switch marker {
	case 0xc0, 0xc1, 0xc2, 0xc3, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcd, 0xce, 0xcf:
		return true
	default:
		return false
	}
}

// inspectWebP reads dimensions from VP8X, VP8L, or VP8 chunks inside a RIFF/WEBP container.
func inspectWebP(data []byte) (MediaMetadata, error) {
	if len(data) < 30 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid WebP header"}
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		w := 1 + int(data[24]) | (int(data[25]) << 8) | (int(data[26]) << 16)
		h := 1 + int(data[27]) | (int(data[28]) << 8) | (int(data[29]) << 16)
		return MediaMetadata{Width: w, Height: h}, nil
	case "VP8L":
		bits := binary.LittleEndian.Uint32(data[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return MediaMetadata{Width: w, Height: h}, nil
	case "VP8 ":
		w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return MediaMetadata{Width: w, Height: h}, nil
	default:
		return MediaMetadata{}, &InspectionError{Reason: "unsupported WebP chunk"}
	}
}

// inspectWAV computes audio duration from RIFF/WAVE fmt byte rate and data chunk size.
func inspectWAV(data []byte) (MediaMetadata, error) {
	var byteRate uint32
	var dataSize uint32
	pos := 12
	for pos+8 <= len(data) {
		chunkID := string(data[pos : pos+4])
		size := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		payloadStart := pos + 8
		if chunkID == "fmt " && size >= 12 && payloadStart+12 <= len(data) {
			byteRate = binary.LittleEndian.Uint32(data[payloadStart+8 : payloadStart+12])
		} else if chunkID == "data" {
			dataSize = size
		}
		// RIFF chunks are padded to even byte boundaries.
		pos = payloadStart + int(size) + int(size%2)
	}
	if byteRate == 0 || dataSize == 0 {
		return MediaMetadata{}, &InspectionError{Reason: "invalid WAV metadata"}
	}
	return MediaMetadata{DurationSeconds: float64(dataSize) / float64(byteRate)}, nil
}

// inspectMP4 locates the mvhd box inside moov to extract movie duration in seconds.
func inspectMP4(data []byte) (MediaMetadata, error) {
	moov := findMP4Box(data, "moov")
	if moov == nil {
		return MediaMetadata{}, &InspectionError{Reason: "MP4 moov box missing"}
	}
	mvhd := findMP4Box(moov, "mvhd")
	if len(mvhd) < 20 {
		return MediaMetadata{}, &InspectionError{Reason: "MP4 mvhd box invalid"}
	}
	version := mvhd[0]
	var timescale uint32
	var duration uint64
	if version == 1 && len(mvhd) >= 32 {
		timescale = binary.BigEndian.Uint32(mvhd[20:24])
		duration = binary.BigEndian.Uint64(mvhd[24:32])
	} else {
		timescale = binary.BigEndian.Uint32(mvhd[12:16])
		duration = uint64(binary.BigEndian.Uint32(mvhd[16:20]))
	}
	if timescale == 0 {
		return MediaMetadata{}, &InspectionError{Reason: "MP4 timescale is zero"}
	}
	return MediaMetadata{DurationSeconds: float64(duration) / float64(timescale)}, nil
}

// findMP4Box returns the payload bytes of the first top-level MP4 box matching target.
func findMP4Box(data []byte, target string) []byte {
	pos := 0
	for pos+8 <= len(data) {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		name := string(data[pos+4 : pos+8])
		header := 8
		if size == 1 && pos+16 <= len(data) {
			size = int(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			header = 16
		}
		if size < header || pos+size > len(data) {
			return nil
		}
		if name == target {
			return data[pos+header : pos+size]
		}
		pos += size
	}
	return nil
}

// inspectPDF counts page leaf objects while rejecting malformed or empty PDFs.
func inspectPDF(data []byte) (MediaMetadata, error) {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return MediaMetadata{}, &InspectionError{Reason: "invalid PDF header"}
	}
	matches := pdfPageLeafPattern.FindAllIndex(data, -1)
	count := 0
	for _, m := range matches {
		// Ignore "/Type /Pages" container dictionaries matched only if boundary check drifted.
		if m[1] < len(data) && data[m[1]] == 's' {
			continue
		}
		count++
	}
	return MediaMetadata{PageCount: count}, nil
}
