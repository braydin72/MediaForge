// Package upgrade implements the "Intelligent Duplicate Resolution" rules from
// MEDIAFORGE_SPEC.md: deciding whether an incoming file is an unambiguous
// upgrade over an existing file at the same library destination, without
// requiring a manual Review Queue decision.
//
// It has no dependency on internal/intake or internal/jobs so both packages
// (which cannot import each other) can share the same decision logic for
// their respective duplicate-at-destination checks.
package upgrade

import (
	"fmt"
	"math"
	"strings"
)

// FileInfo holds the metadata needed to compare two files for an upgrade decision.
type FileInfo struct {
	Codec      string
	Width      int
	Height     int
	BitrateBps int64
	// DurationSec is the container duration in seconds; 0 means unknown.
	DurationSec float64
}

// Decision is the outcome of comparing an incoming file against an existing one.
type Decision int

const (
	Review  Decision = iota // ambiguous — send to Review Queue for manual decision
	Replace                 // incoming is an unambiguous upgrade — replace existing
	Keep                    // existing is an unambiguous upgrade — discard incoming
)

// modernCodecs are treated as an upgrade tier over everything else at equal resolution.
var modernCodecs = map[string]struct{}{
	"hevc": {}, "h265": {}, "x265": {}, "av1": {}, "libaom-av1": {}, "libsvtav1": {},
}

// Duration tolerance: two files whose runtimes differ by more than
// max(durationToleranceMinSec, durationToleranceFrac × longer runtime) are
// not treated as the same content. Either one is truncated/corrupt or they
// are different cuts (theatrical vs extended); neither can be auto-resolved.
const (
	durationToleranceMinSec = 60.0
	durationToleranceFrac   = 0.05
)

// resolutionTolerance is the pixel-count difference treated as "equal
// resolution". Encodes of the same source often differ by a few rows from
// cropping (e.g. 3840x1600 vs 3840x1608); that is not a quality upgrade.
const resolutionTolerance = 0.10

// tier classifies a codec as "modern" or "other" for codec-tier comparison.
// Unknown/empty codecs are reported as "" so callers can treat them as inconclusive.
func tier(codec string) string {
	if codec == "" {
		return ""
	}
	if _, ok := modernCodecs[strings.ToLower(codec)]; ok {
		return "modern"
	}
	return "other"
}

// Decide compares incoming against existing and returns whether the difference
// is unambiguous enough to resolve automatically. bitrateThreshold is the
// fractional bitrate increase required, at equal resolution/codec tier, to
// treat one file as a bitrate upgrade over the other (e.g. 0.25 = 25%).
func Decide(incoming, existing FileInfo, bitrateThreshold float64) (Decision, string) {
	// Runtime mismatch overrides every quality signal: a truncated file can
	// have higher resolution/bitrate and still be the wrong one to keep.
	if incoming.DurationSec > 0 && existing.DurationSec > 0 {
		longer := math.Max(incoming.DurationSec, existing.DurationSec)
		tolerance := math.Max(durationToleranceMinSec, durationToleranceFrac*longer)
		if math.Abs(incoming.DurationSec-existing.DurationSec) > tolerance {
			return Review, fmt.Sprintf("duplicate: runtimes differ — incoming %s vs existing %s; one file may be truncated or a different cut, needs manual decision",
				formatDuration(incoming.DurationSec), formatDuration(existing.DurationSec))
		}
	}

	incomingPixels := incoming.Width * incoming.Height
	existingPixels := existing.Width * existing.Height

	if incomingPixels > 0 && existingPixels > 0 && !withinFraction(float64(incomingPixels), float64(existingPixels), resolutionTolerance) {
		if incomingPixels > existingPixels {
			return Replace, fmt.Sprintf("auto-resolved: incoming resolution %dx%d is higher than existing %dx%d",
				incoming.Width, incoming.Height, existing.Width, existing.Height)
		}
		return Keep, fmt.Sprintf("auto-resolved: existing resolution %dx%d is higher than incoming %dx%d",
			existing.Width, existing.Height, incoming.Width, incoming.Height)
	}

	incomingTier := tier(incoming.Codec)
	existingTier := tier(existing.Codec)
	if incomingTier != "" && existingTier != "" && incomingTier != existingTier {
		if incomingTier == "modern" {
			return Replace, fmt.Sprintf("auto-resolved: incoming codec %s is a modern-codec upgrade over existing %s at equal resolution",
				incoming.Codec, existing.Codec)
		}
		return Keep, fmt.Sprintf("auto-resolved: existing codec %s is a modern-codec upgrade over incoming %s at equal resolution",
			existing.Codec, incoming.Codec)
	}

	if incoming.BitrateBps > 0 && existing.BitrateBps > 0 && bitrateThreshold > 0 {
		incomingBr := float64(incoming.BitrateBps)
		existingBr := float64(existing.BitrateBps)
		if incomingBr >= existingBr*(1+bitrateThreshold) {
			return Replace, fmt.Sprintf("auto-resolved: incoming bitrate %d bps is >=%.0f%% higher than existing %d bps at equal resolution/codec",
				incoming.BitrateBps, bitrateThreshold*100, existing.BitrateBps)
		}
		// A lower incoming bitrate at equal resolution/codec is never auto-discarded:
		// a smaller file from better encoding settings can score the same or higher on
		// quality than the existing one, so this always needs a manual look.
		if existingBr >= incomingBr*(1+bitrateThreshold) {
			return Review, fmt.Sprintf("duplicate: incoming bitrate %d bps is lower than existing %d bps at equal resolution/codec — needs manual quality comparison",
				incoming.BitrateBps, existing.BitrateBps)
		}
	}

	return Review, "duplicate: unable to automatically determine which file is the upgrade"
}

// withinFraction reports whether a and b differ by no more than frac of the larger.
func withinFraction(a, b, frac float64) bool {
	return math.Abs(a-b) <= frac*math.Max(a, b)
}

// formatDuration renders seconds as H:MM:SS for review reasons.
func formatDuration(sec float64) string {
	total := int(sec + 0.5)
	return fmt.Sprintf("%d:%02d:%02d", total/3600, (total/60)%60, total%60)
}
