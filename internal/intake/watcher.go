package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braydin72/mediaforge/internal/config"
	"github.com/braydin72/mediaforge/internal/ffmpeg"
	"github.com/braydin72/mediaforge/internal/jobs"
	"github.com/braydin72/mediaforge/internal/logger"
	"github.com/braydin72/mediaforge/internal/store"
	"github.com/braydin72/mediaforge/internal/util"
	"github.com/google/uuid"
)

// defaultScanInterval is how often the watch folder is polled in production.
const defaultScanInterval = 30 * time.Second

// probeTimeout is the maximum time allowed for a single ffprobe call.
const probeTimeout = 2 * time.Minute

// Watcher polls a watch folder for new video files and drives the intake pipeline.
//
// Lifecycle:
//  1. Scan watch folder every ScanInterval for new video files.
//  2. For each new file, run a stability check (repeated os.Stat until size is
//     stable for StabilityCheck.PassesRequired consecutive reads).
//  3. Run ffprobe to detect the video codec.
//  4. Route: HEVC → log "ready for library move", H264 → log "ready for staging",
//     unknown → Review Queue with specific reason.
//
// ReviewQueueNotifyFn is called when a file is added to the Review Queue.
// filename is the base name of the file; reason is the human-readable failure reason.
type ReviewQueueNotifyFn func(filename, reason string)

type Watcher struct {
	cfg          config.IntakeConfig
	prober       *ffmpeg.Prober
	st           *store.SQLiteStore
	ScanInterval time.Duration // overridable for tests; defaults to defaultScanInterval

	// OnReviewQueueAdd is called each time a file is added to the Review Queue.
	// May be nil.
	OnReviewQueueAdd ReviewQueueNotifyFn

	paused bool // protected by mu

	// EncodeQueue is the job queue used to schedule H264/AVC files for encoding.
	// If nil, AVC files are detected but not queued (logged only).
	EncodeQueue *jobs.Queue

	// EncodePresetID is the preset used when adding AVC files to the encode queue.
	// Defaults to "compress-hevc" when empty.
	EncodePresetID string

	// SmartShrinkQuality is the quality tier for SmartShrink presets ("good" by default).
	SmartShrinkQuality string

	// OutputFormat is the container format for encoded output ("mkv" or "mp4").
	// Used to determine the file extension when resolving the library destination path.
	// Defaults to "mkv" when empty.
	OutputFormat string

	// Orchestrator is the tiered metadata lookup chain (TVDB → TMDB → OMDb).
	// When nil, the lookup step is skipped and the file is moved using parsed filename
	// metadata only.
	Orchestrator *Orchestrator

	// LLMClient is the optional AI verification backend. When nil (or when its
	// configured backend is disabled), files with confidence between review_threshold
	// and confidence_threshold go directly to the Review Queue.
	LLMClient *LLMClient

	// known tracks files we have seen and are currently processing or have processed
	// in this session. Files removed from the watch folder by later pipeline phases
	// will simply not be present on the next scan.
	known map[string]struct{}
	mu    sync.Mutex

	stopCh chan struct{}
}

// NewWatcher creates a Watcher. Call Start in a goroutine to begin polling.
func NewWatcher(cfg *config.IntakeConfig, ffprobePath string, st *store.SQLiteStore) *Watcher {
	return &Watcher{
		cfg:          *cfg,
		prober:       ffmpeg.NewProber(ffprobePath),
		st:           st,
		ScanInterval: defaultScanInterval,
		known:        make(map[string]struct{}),
		stopCh:       make(chan struct{}),
	}
}

// Start begins the polling loop. It blocks until Stop is called or ctx is cancelled.
func (w *Watcher) Start(ctx context.Context) {
	logger.Info("Intake watcher started", "folder", w.cfg.WatchFolder,
		"stability_interval_s", w.cfg.StabilityCheck.IntervalSeconds,
		"stability_passes", w.cfg.StabilityCheck.PassesRequired,
	)

	ticker := time.NewTicker(w.ScanInterval)
	defer ticker.Stop()

	// Scan immediately on start rather than waiting the full interval.
	w.scan(ctx)

	for {
		select {
		case <-ticker.C:
			w.scan(ctx)
		case <-w.stopCh:
			return
		case <-ctx.Done():
			return
		}
	}
}

// Stop signals the watcher to exit after the current scan completes.
func (w *Watcher) Stop() {
	close(w.stopCh)
}

// Pause suspends the periodic scan; files currently being processed continue uninterrupted.
func (w *Watcher) Pause() {
	w.mu.Lock()
	w.paused = true
	w.mu.Unlock()
	logger.Info("Intake watcher paused")
}

// Resume resumes the periodic scan after a Pause.
func (w *Watcher) Resume() {
	w.mu.Lock()
	w.paused = false
	w.mu.Unlock()
	logger.Info("Intake watcher resumed")
}

// Paused reports whether the watcher is currently paused.
func (w *Watcher) Paused() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.paused
}

// scan recursively walks the watch folder and spawns a pipeline goroutine for
// each newly discovered video file, regardless of subdirectory depth.
func (w *Watcher) scan(ctx context.Context) {
	w.mu.Lock()
	paused := w.paused
	w.mu.Unlock()
	if paused {
		return
	}

	err := filepath.WalkDir(w.cfg.WatchFolder, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path == w.cfg.WatchFolder {
				logger.Warn("Intake: watch folder does not exist", "folder", w.cfg.WatchFolder)
				return filepath.SkipAll
			}
			logger.Warn("Intake: scan error", "path", path, "error", err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !ffmpeg.IsVideoFile(d.Name()) {
			return nil
		}

		w.mu.Lock()
		_, seen := w.known[path]
		if !seen {
			w.known[path] = struct{}{}
		}
		w.mu.Unlock()

		if !seen {
			go w.process(ctx, path)
		}
		return nil
	})
	if err != nil {
		logger.Warn("Intake: walk error", "folder", w.cfg.WatchFolder, "error", err)
	}
}

// process runs the full stability → ffprobe → route pipeline for one file.
// It never modifies the file.
func (w *Watcher) process(ctx context.Context, path string) {
	filename := filepath.Base(path)
	logger.Info("Intake: new file detected", "file", filename)

	if err := w.waitForStability(ctx, path); err != nil {
		logger.Warn("Intake: stability check failed", "file", filename, "error", err)
		// Remove from known so it will be retried on the next scan.
		w.mu.Lock()
		delete(w.known, path)
		w.mu.Unlock()
		return
	}

	w.runPipeline(ctx, path)
}

// ProcessFile runs the intake pipeline for a single file, skipping the
// stability check. Intended for manually added files via the API where
// the caller guarantees the file is already fully written.
func (w *Watcher) ProcessFile(ctx context.Context, path string) {
	w.mu.Lock()
	w.known[path] = struct{}{}
	w.mu.Unlock()
	go w.runPipeline(ctx, path)
}

// runPipeline runs ffprobe and routes the file: HEVC to library, H264 to
// staging/encode queue, anything else to the Review Queue.
func (w *Watcher) runPipeline(ctx context.Context, path string) {
	filename := filepath.Base(path)

	// w.known is in-memory only and resets on every process restart, so a
	// restart can make the next scan treat a file still sitting in the watch
	// folder as brand new — even though it already has a pending Review Queue
	// entry a human hasn't acted on yet. Reprocessing it here would, at best,
	// duplicate work and, at worst (auto-resolution enabled), silently
	// auto-replace/auto-keep a file whose fate a human is already deciding.
	// Skip entirely and leave both the file and the existing entry untouched.
	if pending, err := w.st.HasPendingReviewEntry(path); err != nil {
		logger.Warn("Intake: failed to check for an existing pending review entry", "file", filename, "error", err)
	} else if pending {
		logger.Info("Intake: skipping — file already has a pending Review Queue entry awaiting manual decision", "file", filename)
		return
	}

	logger.Info("Intake: file is stable, running codec detection", "file", filename)

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	probe, err := w.prober.Probe(probeCtx, path)
	if err != nil {
		reason := fmt.Sprintf("codec detection failed: %s", err.Error())
		logger.Warn("Intake: ffprobe error", "file", filename, "error", err)
		w.sendToReviewQueue(path, reason, nil, "", store.ReviewCategorySystemFailure)
		return
	}

	switch ClassifyCodec(probe.VideoCodec) {
	case "hevc":
		logger.Info("Intake: modern codec — routing to library",
			"file", filename, "codec", probe.VideoCodec,
			"resolution", fmt.Sprintf("%dx%d", probe.Width, probe.Height),
		)
		w.moveHEVCToLibrary(ctx, path, probe)
	case "encode":
		logger.Info("Intake: routing to encode queue for HEVC transcode",
			"file", filename, "codec", probe.VideoCodec,
			"resolution", fmt.Sprintf("%dx%d", probe.Width, probe.Height),
		)
		w.stageAndEnqueue(ctx, path, probe)
	default:
		var reason string
		if probe.VideoCodec == "" {
			reason = "codec detection failed: no video stream found"
		} else {
			reason = fmt.Sprintf("unrecognized codec: %s", probe.VideoCodec)
		}
		logger.Warn("Intake: unrecognized codec, queuing for review", "file", filename, "codec", probe.VideoCodec)
		w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategorySystemFailure)
	}
}

// stageAndEnqueue moves an AVC file to the staging folder and adds it to the
// encode queue. On any failure the file is sent to the Review Queue with a
// specific reason and the source file is left untouched.
func (w *Watcher) stageAndEnqueue(ctx context.Context, path string, probe *ffmpeg.ProbeResult) {
	filename := filepath.Base(path)

	if w.EncodeQueue == nil {
		logger.Info("Intake: H264 detected but no encode queue configured — skipping", "file", filename)
		return
	}

	if w.cfg.StagingFolder == "" {
		w.sendToReviewQueue(path, "staging folder not configured", probe, "", store.ReviewCategorySystemFailure)
		return
	}

	// Run metadata lookup and confidence gating on the source file BEFORE staging or
	// enqueuing, so a low-confidence match routes to the Review Queue with the file left
	// untouched at its source rather than silently entering the encode queue.
	parsed := ParseFilename(filename)
	result, ok := w.resolveAndGate(ctx, path, &parsed, probe)
	if !ok {
		return
	}
	if result != nil {
		logger.Info("Intake: AVC metadata lookup succeeded",
			"file", filename, "title", result.Title,
			"episode_title", result.EpisodeTitle, "confidence", result.Confidence)
	}

	// Resolve output extension: "preserve" inherits the source container; otherwise
	// use the configured format. ffmpeg.ResolveOutputFormat handles "preserve" by
	// inspecting the input file extension, matching what the worker does at encode time.
	outFmt := ffmpeg.ResolveOutputFormat(filename, w.OutputFormat)
	if outFmt == "" {
		outFmt = "mkv"
	}
	// Corrected filename (metadata-identified title/year/season/episode), used for any
	// Review Queue entry created below so ResolveReviewEntry/ResubmitReviewEntry re-parse
	// the correction instead of the raw source name. Falls back to the raw name when
	// buildCorrectedFilename can't resolve one (e.g. not enough metadata). When naming
	// lookup is disabled, the original name is always kept verbatim.
	var correctedName string
	if w.cfg.EnableNamingLookup {
		correctedName = buildCorrectedFilename(&w.cfg, &parsed, "."+outFmt)
	} else {
		correctedName = strings.TrimSuffix(filename, filepath.Ext(filename)) + "." + outFmt
	}

	stagingPath := filepath.Join(w.cfg.StagingFolder, filename)
	if err := util.SafeMove(path, stagingPath); err != nil {
		reason := fmt.Sprintf("staging move failed: %v", err)
		logger.Warn("Intake: failed to move AVC file to staging", "file", filename, "error", err)
		w.sendToReviewQueue(path, reason, probe, correctedName, store.ReviewCategorySystemFailure)
		return
	}

	presetID := w.EncodePresetID
	if presetID == "" {
		presetID = "compress-hevc"
	}
	quality := w.SmartShrinkQuality
	if quality == "" {
		quality = "good"
	}

	job, err := w.EncodeQueue.Add(stagingPath, presetID, probe, quality)
	if err != nil {
		reason := fmt.Sprintf("failed to queue encode job: %v", err)
		logger.Warn("Intake: failed to enqueue AVC file", "file", filename, "error", err)
		w.sendToReviewQueue(stagingPath, reason, probe, correctedName, store.ReviewCategorySystemFailure)
		return
	}

	var libraryPath string
	if w.cfg.EnableNamingLookup {
		libraryPath = resolveLibraryPath(&w.cfg, &parsed, "."+outFmt)
	} else {
		libraryPath = resolveLibraryPathPassthrough(&w.cfg, &parsed, correctedName)
	}
	if libraryPath != "" {
		w.EncodeQueue.SetLibraryPath(job.ID, libraryPath)
		logger.Info("Intake: AVC file queued for encode",
			"file", filename, "job_id", job.ID,
			"staging", stagingPath, "library", libraryPath,
		)
	} else {
		logger.Info("Intake: AVC file queued for encode (library path pending identification)",
			"file", filename, "job_id", job.ID, "staging", stagingPath,
		)
	}
}

// moveHEVCToLibrary runs metadata lookup, applies confidence gating, and moves
// the file to the library. Any failure routes the file to the Review Queue with
// a specific reason; the source file is never left stranded.
// resolveAndGate runs the tiered metadata lookup for parsed and applies confidence
// gating identically for every codec path: a match below the review threshold, or one
// in the LLM gray zone that the LLM cannot confirm, is routed to the Review Queue (the
// function returns ok=false with path left untouched at its current location). On
// acceptance the confirmed title/year/season/episode/episode-title are merged into
// parsed and the result is returned with ok=true. When no Orchestrator is configured it
// returns (nil, true) so callers proceed without metadata.
func (w *Watcher) resolveAndGate(ctx context.Context, path string, parsed *ParsedFilename, probe *ffmpeg.ProbeResult) (*LookupResult, bool) {
	if !w.cfg.EnableNamingLookup || w.Orchestrator == nil {
		return nil, true
	}
	filename := filepath.Base(path)

	confThreshold := w.cfg.ConfidenceThreshold
	if confThreshold == 0 {
		confThreshold = 0.85
	}
	reviewThreshold := w.cfg.ReviewThreshold
	if reviewThreshold == 0 {
		reviewThreshold = 0.60
	}

	var probeDuration time.Duration
	if probe != nil {
		probeDuration = probe.Duration
	}

	var (
		result *LookupResult
		err    error
	)
	if parsed.IsTV {
		result, err = w.Orchestrator.LookupTV(ctx, parsed, probeDuration, reviewThreshold)
	} else {
		result, err = w.Orchestrator.LookupMovie(ctx, parsed, probeDuration, reviewThreshold)
	}
	if err != nil {
		reason := "no metadata match found: " + err.Error()
		logger.Warn("Intake: metadata lookup failed", "file", filename, "error", err)
		w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
		return nil, false
	}

	if result.MultiPartUnconfirmed {
		reason := fmt.Sprintf("possible combined multi-part episode (%q) — could not confirm via duration, needs manual review", parsed.ParsedEpisodeTitle)
		logger.Warn("Intake: combined multi-part episode unconfirmed", "file", filename, "reason", reason)
		w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryUnresolvedMultipart)
		return nil, false
	}

	if result.TitleMismatchUnresolved || result.SeriesAmbiguous {
		resolved, reason := w.resolveUncertainTVDBMatch(ctx, filename, parsed, result, confThreshold)
		if resolved == nil {
			category := store.ReviewCategoryMetadataFailure
			if result.TitleMismatchUnresolved {
				category = store.ReviewCategoryUnresolvedMultipart
			}
			w.sendToReviewQueue(path, reason, probe, "", category)
			return nil, false
		}
		result = resolved
	} else if result.Confidence < reviewThreshold {
		reason := fmt.Sprintf("low confidence match (%.0f%%) for %q", result.Confidence*100, result.Title)
		logger.Warn("Intake: confidence below review threshold", "file", filename, "confidence", result.Confidence)
		w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
		return nil, false
	}

	if result.Confidence < confThreshold {
		// Confidence is between review_threshold and confidence_threshold — try LLM.
		if w.LLMClient == nil {
			reason := fmt.Sprintf("confidence %.0f%% requires LLM verification — LLM not configured", result.Confidence*100)
			w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
			return nil, false
		}
		logger.Info("Intake: querying LLM for verification",
			"file", filename, "candidate", result.Title, "confidence", result.Confidence)
		llmResult, llmErr := w.LLMClient.Verify(ctx, parsed, []*LookupResult{result})
		if llmErr != nil {
			reason := fmt.Sprintf("LLM verification failed: %v", llmErr)
			logger.Warn("Intake: LLM verification error", "file", filename, "error", llmErr)
			w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
			return nil, false
		}
		if llmResult.Disabled {
			reason := fmt.Sprintf("confidence %.0f%% requires LLM verification — LLM not configured", result.Confidence*100)
			logger.Warn("Intake: LLM not configured, cannot verify", "file", filename)
			w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
			return nil, false
		}
		logger.Info("Intake: LLM verification result",
			"file", filename, "candidate_id", llmResult.CandidateID,
			"confidence", llmResult.Confidence, "reasoning", llmResult.Reasoning)
		if llmResult.CandidateID == "none" || llmResult.Confidence < reviewThreshold {
			reason := fmt.Sprintf("LLM verification rejected match: %s", llmResult.Reasoning)
			logger.Warn("Intake: LLM rejected match", "file", filename)
			w.sendToReviewQueue(path, reason, probe, "", store.ReviewCategoryMetadataFailure)
			return nil, false
		}
		result.Confidence = llmResult.Confidence
	}

	// Merge confirmed metadata into parsed for path resolution. Season/Episode may have
	// been corrected by episode-name reconciliation during lookup.
	parsed.Title = result.Title
	if result.Year > 0 {
		parsed.Year = result.Year
	}
	if result.Season > 0 {
		parsed.Season = result.Season
	}
	if result.Episode > 0 {
		parsed.Episode = result.Episode
	}
	if result.Episode2 > 0 {
		// Confirmed combined multi-part episode: keep the source's own title
		// (it was written for this exact file) instead of overwriting it with
		// TVDB's single-episode title, which would only describe half of it.
		parsed.Episode2 = result.Episode2
		parsed.EpisodeTitle = parsed.ParsedEpisodeTitle
	} else {
		parsed.EpisodeTitle = result.EpisodeTitle
	}
	return result, true
}

// resolveUncertainTVDBMatch handles a TVDB result whose series pick was a
// near-tie (SeriesAmbiguous) or whose episode title couldn't be reconciled on
// the chosen series (TitleMismatchUnresolved). The chosen series and its
// alternates are offered to the LLM together; the LLM's pick is accepted only
// at or above confThreshold, since these are exactly the close calls that must
// not be guessed. Returns the accepted candidate, or nil and a Review Queue
// reason explaining why it couldn't be resolved.
func (w *Watcher) resolveUncertainTVDBMatch(ctx context.Context, filename string, parsed *ParsedFilename, result *LookupResult, confThreshold float64) (*LookupResult, string) {
	candidates := make([]*LookupResult, 0, 1+len(result.Alternates))
	candidates = append(candidates, result)
	candidates = append(candidates, result.Alternates...)

	var reason string
	if result.TitleMismatchUnresolved {
		reason = fmt.Sprintf("episode title in filename (%q) does not match TVDB's episode at S%02dE%02d (%q), and no confident alternate episode was found",
			parsed.ParsedEpisodeTitle, result.Season, result.Episode, result.EpisodeTitle)
	} else {
		names := make([]string, 0, len(candidates))
		for _, c := range candidates {
			names = append(names, fmt.Sprintf("%q", c.Title))
		}
		reason = fmt.Sprintf("TVDB series match for %q is ambiguous — candidates scored too close to call: %s",
			parsed.Title, strings.Join(names, ", "))
	}
	logger.Warn("Intake: uncertain TVDB match", "file", filename, "reason", reason, "candidates", len(candidates))

	if w.LLMClient == nil {
		return nil, reason + " — LLM not configured, needs manual review"
	}
	logger.Info("Intake: querying LLM to resolve uncertain TVDB match",
		"file", filename, "candidates", len(candidates))
	llmResult, err := w.LLMClient.Verify(ctx, parsed, candidates)
	if err != nil {
		logger.Warn("Intake: LLM verification error", "file", filename, "error", err)
		return nil, fmt.Sprintf("%s — LLM verification failed (%v), needs manual review", reason, err)
	}
	if llmResult.Disabled {
		return nil, reason + " — LLM not configured, needs manual review"
	}
	logger.Info("Intake: LLM verification result",
		"file", filename, "candidate_id", llmResult.CandidateID,
		"confidence", llmResult.Confidence, "reasoning", llmResult.Reasoning)

	idx, convErr := strconv.Atoi(llmResult.CandidateID)
	if convErr != nil || idx < 1 || idx > len(candidates) {
		return nil, fmt.Sprintf("%s — LLM found no matching candidate (%s), needs manual review", reason, llmResult.Reasoning)
	}
	chosen := candidates[idx-1]
	if llmResult.Confidence < confThreshold {
		return nil, fmt.Sprintf("%s — LLM suggested %q S%02dE%02d (%q) at only %.0f%% confidence (%s), needs manual review",
			reason, chosen.Title, chosen.Season, chosen.Episode, chosen.EpisodeTitle, llmResult.Confidence*100, llmResult.Reasoning)
	}

	logger.Info("Intake: LLM resolved uncertain TVDB match",
		"file", filename, "series", chosen.Title, "tvdb_id", chosen.TVDBSeriesID,
		"season", chosen.Season, "episode", chosen.Episode, "episode_title", chosen.EpisodeTitle)
	resolved := *chosen
	resolved.TitleMismatchUnresolved = false
	resolved.SeriesAmbiguous = false
	resolved.Alternates = nil
	resolved.Confidence = llmResult.Confidence
	return &resolved, ""
}

func (w *Watcher) moveHEVCToLibrary(ctx context.Context, path string, probe *ffmpeg.ProbeResult) {
	filename := filepath.Base(path)
	parsed := ParseFilename(filename)

	if _, ok := w.resolveAndGate(ctx, path, &parsed, probe); !ok {
		return
	}

	ext := filepath.Ext(filename)
	// Corrected filename (metadata-identified title/year/season/episode), used for any
	// Review Queue entry created below so ResolveReviewEntry/ResubmitReviewEntry re-parse
	// the correction instead of the raw source name. When naming lookup is disabled, the
	// original name is always kept verbatim.
	var correctedName, libraryPath string
	if w.cfg.EnableNamingLookup {
		correctedName = buildCorrectedFilename(&w.cfg, &parsed, ext)
		libraryPath = resolveLibraryPath(&w.cfg, &parsed, ext)
	} else {
		correctedName = filename
		libraryPath = resolveLibraryPathPassthrough(&w.cfg, &parsed, filename)
	}
	if libraryPath == "" {
		reason := "could not resolve library destination path from metadata"
		logger.Warn("Intake: HEVC library path resolution failed", "file", filename)
		w.sendToReviewQueue(path, reason, probe, correctedName, store.ReviewCategorySystemFailure)
		return
	}

	// Check for a pre-existing file at the destination before moving.
	dupRes := checkDuplicate(ctx, w.prober, path, libraryPath, probe, w.cfg.DuplicateResolution, w.cfg.DuplicateBitrateUpgradeThreshold)
	switch dupRes.decision {
	case dupSendReview:
		logger.Warn("Intake: HEVC duplicate at destination, queuing for review",
			"file", filename, "destination", libraryPath)
		w.sendDuplicateToReviewQueue(path, dupRes.reason, probe, dupRes.ctx, correctedName)
		return
	case dupAutoKeep:
		logger.Info("Intake: HEVC duplicate auto-resolved, keeping existing library file",
			"file", filename, "destination", libraryPath, "reason", dupRes.reason)
		discarded, err := util.MoveToDiscard(path, w.cfg.EffectiveDiscardFolder())
		if err != nil {
			reason := fmt.Sprintf("duplicate auto-resolve chose to keep the existing library file (%s) but moving the incoming file to the discard folder failed: %v", dupRes.reason, err)
			logger.Warn("Intake: auto-keep discard move failed, queuing for review", "file", filename, "error", err)
			w.sendDuplicateToReviewQueue(path, reason, probe, dupRes.ctx, correctedName)
			return
		}
		logger.Info("Intake: incoming file moved to discard folder", "file", filename, "discarded", discarded)
		return
	}

	// Auto-replace: preserve the library file being replaced in the discard
	// folder first, so an automatic decision is never an unrecoverable delete.
	var replacedNote string
	if dupRes.decision == dupAutoReplace {
		discarded, err := util.MoveToDiscard(libraryPath, w.cfg.EffectiveDiscardFolder())
		if err != nil {
			reason := fmt.Sprintf("duplicate auto-resolve chose to replace the existing library file (%s) but moving it to the discard folder failed: %v", dupRes.reason, err)
			logger.Warn("Intake: auto-replace discard move failed, queuing for review", "file", filename, "error", err)
			w.sendDuplicateToReviewQueue(path, reason, probe, dupRes.ctx, correctedName)
			return
		}
		logger.Info("Intake: replaced library file moved to discard folder", "destination", libraryPath, "discarded", discarded)
		replacedNote = fmt.Sprintf("; the library file it was replacing was moved to %s", discarded)
	}

	logger.Info("Intake: HEVC moving to library", "file", filename, "destination", libraryPath, "reason", dupRes.reason)
	if err := util.SafeMove(path, libraryPath); err != nil {
		reason := fmt.Sprintf("library move failed: %v%s", err, replacedNote)
		logger.Warn("Intake: HEVC move error", "file", filename, "error", err)
		w.sendToReviewQueue(path, reason, probe, correctedName, store.ReviewCategorySystemFailure)
		return
	}
	logger.Info("Intake: HEVC successfully moved to library", "file", filename, "destination", libraryPath)
}

// waitForStability polls the file size every StabilityCheck.IntervalSeconds seconds
// until StabilityCheck.PassesRequired consecutive reads return the same non-zero size,
// then confirms the file is fully released by attempting an exclusive open. On Windows,
// the reported file size can appear stable momentarily during an active copy, so both
// signals must pass before the file is considered ready.
func (w *Watcher) waitForStability(ctx context.Context, path string) error {
	interval := time.Duration(w.cfg.StabilityCheck.IntervalSeconds) * time.Second
	required := w.cfg.StabilityCheck.PassesRequired

	var lastSize int64 = -1
	consecutive := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.stopCh:
			return fmt.Errorf("watcher stopped")
		case <-time.After(interval):
		}

		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("stat: %w", err)
		}

		size := info.Size()
		if size == 0 {
			// File is empty — still being created; reset and keep waiting.
			consecutive = 0
			lastSize = 0
			continue
		}

		if size == lastSize {
			consecutive++
			if consecutive >= required {
				// Size is stable — confirm the file is not held open for writing
				// by attempting an exclusive open. On Windows this fails while a
				// copy is in progress even when the reported size is stable.
				f, openErr := os.OpenFile(path, os.O_RDWR, 0)
				if openErr != nil {
					// File still locked; reset size streak and keep waiting.
					consecutive = 0
					continue
				}
				f.Close()
				return nil
			}
		} else {
			consecutive = 1
			lastSize = size
		}
	}
}

// sendToReviewQueue persists a Review Queue entry for the given file.
// probe may be nil if ffprobe itself failed. correctedFilename, when non-empty,
// overrides the stored Filename with metadata-corrected naming-template output
// (e.g. from resolveAndGate) instead of the raw source basename — this is what
// ResolveReviewEntry/ResubmitReviewEntry later re-parse via ParseFilename, so a
// caller that already identified corrected title/year/season/episode metadata
// before routing to review must pass it here or that correction is lost.
func (w *Watcher) sendToReviewQueue(path, reason string, probe *ffmpeg.ProbeResult, correctedFilename string, category store.ReviewEntryCategory) {
	var ffprobeJSON string
	if probe != nil {
		if b, err := json.Marshal(probe); err == nil {
			ffprobeJSON = string(b)
		}
	}

	filename := correctedFilename
	if filename == "" {
		filename = filepath.Base(path)
	}

	entry := store.ReviewEntry{
		ID:           uuid.New().String(),
		OriginalPath: path,
		Filename:     filename,
		Reason:       reason,
		FFProbeInfo:  ffprobeJSON,
		Category:     string(category),
		Status:       "pending",
		CreatedAt:    time.Now().UTC(),
	}

	if err := w.st.AddToReviewQueue(&entry); err != nil {
		logger.Error("Intake: failed to save review queue entry", "file", entry.Filename, "error", err)
	} else {
		logger.Info("Intake: added to review queue", "file", entry.Filename, "reason", reason)
		if w.OnReviewQueueAdd != nil {
			w.OnReviewQueueAdd(entry.Filename, reason)
		}
	}
}

// sendDuplicateToReviewQueue is like sendToReviewQueue but also persists a
// DuplicateContext so the UI can show incoming/existing file details and offer
// Replace or Keep Existing actions. See sendToReviewQueue for correctedFilename.
func (w *Watcher) sendDuplicateToReviewQueue(path, reason string, probe *ffmpeg.ProbeResult, dupCtx *DuplicateContext, correctedFilename string) {
	var ffprobeJSON string
	if probe != nil {
		if b, err := json.Marshal(probe); err == nil {
			ffprobeJSON = string(b)
		}
	}

	filename := correctedFilename
	if filename == "" {
		filename = filepath.Base(path)
	}

	entry := store.ReviewEntry{
		ID:            uuid.New().String(),
		OriginalPath:  path,
		Filename:      filename,
		Reason:        reason,
		FFProbeInfo:   ffprobeJSON,
		DuplicateInfo: marshalDuplicateContext(dupCtx),
		Category:      string(store.ReviewCategoryDuplicate),
		Status:        "pending",
		CreatedAt:     time.Now().UTC(),
	}

	if err := w.st.AddToReviewQueue(&entry); err != nil {
		logger.Error("Intake: failed to save duplicate review queue entry", "file", entry.Filename, "error", err)
	} else {
		logger.Info("Intake: duplicate added to review queue", "file", entry.Filename, "reason", reason)
		if w.OnReviewQueueAdd != nil {
			w.OnReviewQueueAdd(entry.Filename, reason)
		}
	}
}

// knownVideoCodecs is the set of codec_name values ffprobe reports for standard video
// codecs. Any codec in this set that is not hevc/av1 routes to the encode queue.
// Codecs absent from this set route to the Review Queue as "unrecognized codec".
var knownVideoCodecs = map[string]struct{}{
	// H.265 / HEVC
	"hevc": {}, "h265": {}, "x265": {},
	// AV1
	"av1": {}, "libaom-av1": {}, "libsvtav1": {},
	// H.264 / AVC
	"h264": {}, "avc": {}, "x264": {},
	// MPEG-1 / MPEG-2
	"mpeg1video": {}, "mpeg2video": {},
	// MPEG-4 ASP (DivX, XviD)
	"mpeg4": {}, "divx": {}, "xvid": {},
	// Microsoft VC-1 / WMV
	"vc1": {}, "wmv1": {}, "wmv2": {}, "wmv3": {},
	// VP family
	"vp6": {}, "vp6f": {}, "vp6a": {}, "vp8": {}, "vp9": {},
	// Other common video codecs
	"theora": {}, "mjpeg": {}, "flv1": {}, "prores": {}, "dnxhd": {}, "dnxhr": {},
	"h263": {}, "h261": {}, "rv10": {}, "rv20": {}, "rv30": {}, "rv40": {},
	"svq1": {}, "svq3": {}, "cinepak": {}, "msvideo1": {},
	"indeo2": {}, "indeo3": {}, "indeo4": {}, "indeo5": {},
}

// ClassifyCodec maps a raw ffprobe codec_name to one of "hevc", "encode", or "unknown".
//
//   - "hevc"    — already a modern codec; move directly to library (HEVC and AV1).
//   - "encode"  — known video codec that needs transcoding to HEVC.
//   - "unknown" — not a recognized video codec; route to Review Queue.
func ClassifyCodec(codec string) string {
	lower := strings.ToLower(codec)
	switch lower {
	case "hevc", "h265", "x265", "av1", "libaom-av1", "libsvtav1":
		return "hevc"
	}
	if _, ok := knownVideoCodecs[lower]; ok {
		return "encode"
	}
	return "unknown"
}
