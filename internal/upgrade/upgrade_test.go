package upgrade

import "testing"

func TestDecide_ResolutionMismatch(t *testing.T) {
	incoming := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 4_000_000}
	existing := FileInfo{Codec: "hevc", Width: 1280, Height: 720, BitrateBps: 4_000_000}

	if d, _ := Decide(incoming, existing, 0.25); d != Replace {
		t.Errorf("higher-res incoming: got %v, want Replace", d)
	}
	if d, _ := Decide(existing, incoming, 0.25); d != Keep {
		t.Errorf("higher-res existing: got %v, want Keep", d)
	}
}

func TestDecide_CodecTier(t *testing.T) {
	incoming := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 4_000_000}
	existing := FileInfo{Codec: "h264", Width: 1920, Height: 1080, BitrateBps: 4_000_000}

	if d, _ := Decide(incoming, existing, 0.25); d != Replace {
		t.Errorf("hevc over h264 at equal res: got %v, want Replace", d)
	}
	if d, _ := Decide(existing, incoming, 0.25); d != Keep {
		t.Errorf("h264 incoming vs hevc existing: got %v, want Keep", d)
	}
}

func TestDecide_Bitrate(t *testing.T) {
	incoming := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 6_000_000}
	existing := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 4_000_000}

	if d, _ := Decide(incoming, existing, 0.25); d != Replace {
		t.Errorf("50%% higher bitrate at equal res/codec: got %v, want Replace", d)
	}

	// Within threshold — too close to call.
	close := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 4_500_000}
	if d, _ := Decide(close, existing, 0.25); d != Review {
		t.Errorf("bitrate within threshold: got %v, want Review", d)
	}

	// A lower incoming bitrate (e.g. a re-encode with a better shrink ratio) is
	// never auto-discarded — quality could be equal or better despite the size
	// drop, so it always needs a manual look rather than an auto-Keep.
	lower := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, BitrateBps: 2_000_000}
	if d, _ := Decide(lower, existing, 0.25); d != Review {
		t.Errorf("lower incoming bitrate at equal res/codec: got %v, want Review", d)
	}
}

func TestDecide_Ambiguous(t *testing.T) {
	incoming := FileInfo{Codec: "", Width: 0, Height: 0, BitrateBps: 0}
	existing := FileInfo{Codec: "", Width: 0, Height: 0, BitrateBps: 0}

	if d, _ := Decide(incoming, existing, 0.25); d != Review {
		t.Errorf("no comparable data: got %v, want Review", d)
	}
}

// Real case: "The Polar Express (2004)" — the library copy was a truncated
// 27-minute file at 3840x1608; a full-length re-download at 3840x1600 was
// auto-discarded because 1608 > 1600. A runtime mismatch must go to Review.
func TestDecide_DurationMismatchGoesToReview(t *testing.T) {
	incoming := FileInfo{Codec: "hevc", Width: 3840, Height: 1600, BitrateBps: 20_000_000, DurationSec: 100 * 60}
	existing := FileInfo{Codec: "hevc", Width: 3840, Height: 1608, BitrateBps: 20_000_000, DurationSec: 27 * 60}

	if d, reason := Decide(incoming, existing, 0.25); d != Review {
		t.Errorf("truncated existing file: got %v (%s), want Review", d, reason)
	}
	// Even an otherwise-unambiguous resolution upgrade must not override a runtime mismatch.
	bigger := FileInfo{Codec: "hevc", Width: 3840, Height: 2160, BitrateBps: 20_000_000, DurationSec: 27 * 60}
	if d, _ := Decide(bigger, incoming, 0.25); d != Review {
		t.Errorf("higher-res but truncated incoming: got %v, want Review", d)
	}
}

func TestDecide_DurationWithinTolerance(t *testing.T) {
	// Same movie, different releases: a few seconds of runtime difference is normal.
	incoming := FileInfo{Codec: "hevc", Width: 3840, Height: 2160, DurationSec: 6000}
	existing := FileInfo{Codec: "hevc", Width: 1920, Height: 1080, DurationSec: 6030}
	if d, _ := Decide(incoming, existing, 0.25); d != Replace {
		t.Errorf("runtimes within tolerance, higher-res incoming: got %v, want Replace", d)
	}
	// Unknown duration on one side keeps the prior behavior.
	existing.DurationSec = 0
	if d, _ := Decide(incoming, existing, 0.25); d != Replace {
		t.Errorf("unknown existing duration: got %v, want Replace", d)
	}
}

func TestDecide_CropDifferenceIsEqualResolution(t *testing.T) {
	// 3840x1600 vs 3840x1608 is a crop difference, not a resolution upgrade;
	// with nothing else to separate them it must go to Review.
	incoming := FileInfo{Codec: "hevc", Width: 3840, Height: 1600, BitrateBps: 20_000_000}
	existing := FileInfo{Codec: "hevc", Width: 3840, Height: 1608, BitrateBps: 20_000_000}
	if d, reason := Decide(incoming, existing, 0.25); d != Review {
		t.Errorf("crop-only difference: got %v (%s), want Review", d, reason)
	}
}
