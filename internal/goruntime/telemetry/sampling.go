// Package telemetry sampling and log-level helpers implement OTEL_TRACES_SAMPLER,
// OTEL_TRACES_SAMPLER_ARG, HARNEST_LOG_LEVEL, and W3C trace-flag parsing.
package telemetry

import (
	"log/slog"
	"math"
	"strconv"
	"strings"
)

// TraceSampler decides whether a span is recorded and exported according to OpenTelemetry sampler modes.
type TraceSampler struct {
	Mode  string
	Ratio float64
}

// defaultTraceSampler returns the OpenTelemetry default sampler (parentbased_always_on).
func defaultTraceSampler() TraceSampler {
	return TraceSampler{Mode: "parentbased_always_on", Ratio: 1.0}
}

// parseTraceSampler parses OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG into a TraceSampler.
func parseTraceSampler(name, arg string) TraceSampler {
	mode := strings.ToLower(strings.TrimSpace(name))
	// Fall back to the OpenTelemetry default when unset or unrecognized.
	if !isSupportedSamplerMode(mode) {
		return defaultTraceSampler()
	}
	return TraceSampler{
		Mode:  mode,
		Ratio: parseSamplerRatio(arg),
	}
}

// isSupportedSamplerMode reports whether mode matches a supported OTEL_TRACES_SAMPLER token.
func isSupportedSamplerMode(mode string) bool {
	switch mode {
	case "always_on", "always_off", "traceidratio",
		"parentbased_always_on", "parentbased_always_off", "parentbased_traceidratio":
		return true
	default:
		return false
	}
}

// parseSamplerRatio parses and clamps OTEL_TRACES_SAMPLER_ARG into [0, 1], defaulting to 1.0.
func parseSamplerRatio(raw string) float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 1.0
	}
	val, err := strconv.ParseFloat(trimmed, 64)
	// Reject malformed or NaN arguments by falling back to full sampling.
	if err != nil || math.IsNaN(val) {
		return 1.0
	}
	if val < 0 {
		return 0
	}
	if val > 1 {
		return 1
	}
	return val
}

// shouldSample evaluates the sampler decision for traceID given optional parent trace context.
func (s TraceSampler) shouldSample(traceID string, hasParent, parentSampled bool) bool {
	mode := strings.ToLower(strings.TrimSpace(s.Mode))
	// Follow the incoming W3C trace-flags sampled bit for parentbased_* samplers.
	if strings.HasPrefix(mode, "parentbased_") && hasParent {
		return parentSampled
	}
	base := strings.TrimPrefix(mode, "parentbased_")
	switch base {
	case "always_off":
		return false
	case "traceidratio":
		return sampleByTraceID(traceID, s.Ratio)
	default:
		return true
	}
}

// sampleByTraceID deterministically samples traceID against ratio in [0, 1] using the lower 64 bits.
func sampleByTraceID(traceID string, ratio float64) bool {
	if ratio <= 0 {
		return false
	}
	if ratio >= 1 {
		return true
	}
	// Inspect the trailing 16 hex digits (lower 64 bits) per OpenTelemetry TraceIdRatioBased semantics.
	if len(traceID) < 16 {
		return false
	}
	lowHex := traceID[len(traceID)-16:]
	lowBits, err := strconv.ParseUint(lowHex, 16, 64)
	if err != nil {
		return false
	}
	threshold := uint64(ratio * float64(math.MaxUint64))
	return lowBits < threshold
}

// parseTraceparentWithFlags validates W3C traceparent and extracts traceID, spanID, and sampled flag.
func parseTraceparentWithFlags(header string) (string, string, bool, bool) {
	parts := strings.Split(strings.TrimSpace(header), "-")
	if len(parts) != 4 || parts[0] != "00" {
		return "", "", false, false
	}
	if !isHexOfLen(parts[1], 32) || !isHexOfLen(parts[2], 16) || !isHexOfLen(parts[3], 2) {
		return "", "", false, false
	}
	flags, err := strconv.ParseUint(parts[3], 16, 8)
	if err != nil {
		return "", "", false, false
	}
	return strings.ToLower(parts[1]), strings.ToLower(parts[2]), (flags & 0x01) != 0, true
}

// parseLogLevel parses HARNEST_LOG_LEVEL into a slog.Level, defaulting to slog.LevelInfo.
func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	case "fatal", "critical":
		return slog.LevelError + 4
	default:
		return slog.LevelInfo
	}
}

// severityToSlogLevel maps an OTLP-style severity string onto the nearest slog.Level.
func severityToSlogLevel(severity string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(severity)) {
	case "TRACE", "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	case "FATAL", "CRITICAL":
		return slog.LevelError + 4
	default:
		return slog.LevelInfo
	}
}
