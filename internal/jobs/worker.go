package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braydin72/mediaforge/internal/config"
	"github.com/braydin72/mediaforge/internal/ffmpeg"
	"github.com/braydin72/mediaforge/internal/ffmpeg/vmaf"
	"github.com/braydin72/mediaforge/internal/logger"
	"github.com/braydin72/mediaforge/internal/upgrade"
	"github.com/braydin72/mediaforge/internal/util"
)

// CacheInvalidator is called when a file is transcoded to invalidate cached probe data
type CacheInvalidator func(path string)

// Worker processes transcoding jobs from the queue
type Worker struct {
	id              int
	pool            *WorkerPool
	queue           *Queue
	transcoder      *ffmpeg.Transcoder
	prober          *ffmpeg.Prober
	cfg             *config.Config
	invalidateCache CacheInvalidator

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Currently running job (for cancellation)
	currentJobMu sync.Mutex
	currentJob   *Job
	jobCancel    context.CancelFunc
	jobDone      chan struct{} // Closed when current job finishes
}

// WorkerPool manages multiple workers
type WorkerPool struct {
	mu              sync.Mutex
	workers         []*Worker
	queue           *Queue
	cfg             *config.Config
	invalidateCache CacheInvalidator
	nextWorkerID    int

	ctx    context.Context
	cancel context.CancelFunc

	// Pause state - when true, workers won't pick up new jobs
	paused   bool
	pausedMu sync.RWMutex

	// Semaphore for VMAF analysis - configurable independently of worker count
	// VMAF is CPU-intensive so we limit concurrent analyses to control CPU usage
	analysisMu    sync.Mutex
	analysisCount int // Currently running analyses
	analysisLimit int // Max concurrent analyses (from config, 1-3)

	// OnLibraryMoveComplete is called when an intake job's encoded output is
	// successfully moved to its library path. May be nil.
	// The job copy has OutputPath set to the final library location.
	OnLibraryMoveComplete func(job *Job)

	// Priority-batch tracking for Manual Add "Start Encode": job IDs
	// currently outstanding from a priority batch, and whether the pool
	// should automatically re-pause once they've all finished (set when the
	// batch was started while the queue was paused). See BeginPriorityBatch.
	priorityMu        sync.Mutex
	priorityRemaining map[string]struct{}
	priorityRepause   bool
}

// SmartShrink quality thresholds (hardcoded for simplicity)
const (
	vmafAcceptable = 85.0
	vmafGood       = 90.0
	vmafExcellent  = 94.0
)

// smartShrinkFallbackTolerance is how far (in VMAF points) a size-retry step
// may score below the best-effort ceiling and still be accepted, when the
// content never clears the tier's threshold at any CRF (see
// runSmartShrinkAnalysis's bestEffort return value). Mirrors
// vmaf.bestEffortFallbackTolerance's rationale.
const smartShrinkFallbackTolerance = 2.0

// runningJob tracks a job being processed by a worker.
// Used by Resize and Pause to collect and manage running jobs.
type runningJob struct {
	worker *Worker
	jobID  string
}

// getSmartShrinkThreshold returns the VMAF threshold for a quality tier
func getSmartShrinkThreshold(quality string) float64 {
	switch quality {
	case "acceptable":
		return vmafAcceptable
	case "excellent":
		return vmafExcellent
	default:
		return vmafGood
	}
}

// NewWorkerPool creates a new worker pool
func NewWorkerPool(queue *Queue, cfg *config.Config, invalidateCache CacheInvalidator) *WorkerPool {
	ctx, cancel := context.WithCancel(context.Background())

	// Use configured limit for concurrent VMAF analyses.
	// VMAF scoring is CPU-intensive (libvmaf cannot be hardware accelerated).
	// Each analysis uses ~50% of CPU cores, so multiple concurrent analyses
	// can saturate the CPU. Default is 1 for media server friendliness.
	analysisLimit := ClampAnalysisCount(cfg.MaxConcurrentAnalyses)

	pool := &WorkerPool{
		workers:           make([]*Worker, 0, cfg.Workers),
		queue:             queue,
		cfg:               cfg,
		invalidateCache:   invalidateCache,
		nextWorkerID:      0,
		ctx:               ctx,
		cancel:            cancel,
		analysisLimit:     analysisLimit, // Allow concurrent analysis matching worker count
		priorityRemaining: make(map[string]struct{}),
	}

	// Create workers
	for i := 0; i < cfg.Workers; i++ {
		pool.workers = append(pool.workers, pool.createWorker())
	}

	go pool.watchPriorityBatch()

	return pool
}

// BeginPriorityBatch registers jobIDs as an outstanding priority batch
// (Manual Add "Start Encode"). If the queue is currently paused, it is
// unpaused so the batch runs immediately, and automatically re-paused once
// every job in the batch reaches a terminal state — matching the spec: "if
// queue was paused: starts encoding, stops after last selected file
// completes, returns to paused state." If the queue was already running,
// jobs are simply left to run in priority order with no pause-state change.
func (p *WorkerPool) BeginPriorityBatch(jobIDs []string) {
	if len(jobIDs) == 0 {
		return
	}
	wasPaused := p.IsPaused()

	p.priorityMu.Lock()
	for _, id := range jobIDs {
		p.priorityRemaining[id] = struct{}{}
	}
	if wasPaused {
		p.priorityRepause = true
	}
	p.priorityMu.Unlock()

	if wasPaused {
		p.Unpause()
	}
}

// watchPriorityBatch subscribes to queue events for the lifetime of the pool
// and re-pauses the queue once an outstanding priority batch has fully
// drained, if that batch was started while the queue was paused.
func (p *WorkerPool) watchPriorityBatch() {
	ch := p.queue.Subscribe()
	defer p.queue.Unsubscribe(ch)

	for {
		select {
		case <-p.ctx.Done():
			return
		case event, ok := <-ch:
			if !ok {
				return
			}
			if event.Job == nil {
				continue
			}
			switch event.Type {
			case "complete", "failed", "cancelled", "skipped":
			default:
				continue
			}

			p.priorityMu.Lock()
			delete(p.priorityRemaining, event.Job.ID)
			done := len(p.priorityRemaining) == 0 && p.priorityRepause
			if done {
				p.priorityRepause = false
			}
			p.priorityMu.Unlock()

			if done {
				p.Pause()
			}
		}
	}
}

// createWorker creates a new worker with the next available ID
func (p *WorkerPool) createWorker() *Worker {
	worker := &Worker{
		id:              p.nextWorkerID,
		pool:            p,
		queue:           p.queue,
		transcoder:      ffmpeg.NewTranscoder(p.cfg.FFmpegPath),
		prober:          ffmpeg.NewProber(p.cfg.FFprobePath),
		cfg:             p.cfg,
		invalidateCache: p.invalidateCache,
	}
	p.nextWorkerID++
	return worker
}

// Start starts all workers
func (p *WorkerPool) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, w := range p.workers {
		w.Start(p.ctx)
	}
}

// Stop stops all workers gracefully
func (p *WorkerPool) Stop() {
	p.cancel()

	p.mu.Lock()
	workers := make([]*Worker, len(p.workers))
	copy(workers, p.workers)
	p.mu.Unlock()

	for _, w := range workers {
		w.Stop()
	}
}

// CancelJob cancels a specific job if it's currently running
func (p *WorkerPool) CancelJob(jobID string) bool {
	p.mu.Lock()
	workers := make([]*Worker, len(p.workers))
	copy(workers, p.workers)
	p.mu.Unlock()

	for _, w := range workers {
		if done := w.CancelCurrentJob(jobID); done != nil {
			return true
		}
	}
	return false
}

// Resize changes the number of workers in the pool
// If n > current, new workers are started immediately
// If n < current, excess workers are stopped immediately
// Jobs are cancelled in reverse order (most recently added jobs cancelled first)
func (p *WorkerPool) Resize(n int) {
	n = ClampWorkerCount(n)

	p.mu.Lock()
	defer p.mu.Unlock()

	current := len(p.workers)

	if n > current {
		// Add workers
		for i := current; i < n; i++ {
			worker := p.createWorker()
			worker.Start(p.ctx)
			p.workers = append(p.workers, worker)
		}
	} else if n < current {
		// Remove excess workers immediately
		// Cancel jobs in reverse order (most recently added jobs first)
		workersToStop := current - n

		// First, collect all running jobs and their workers
		var runningJobs []runningJob
		for _, w := range p.workers {
			w.currentJobMu.Lock()
			if w.currentJob != nil {
				runningJobs = append(runningJobs, runningJob{
					worker: w,
					jobID:  w.currentJob.ID,
				})
			}
			w.currentJobMu.Unlock()
		}

		// Sort running jobs by job ID descending (newest first)
		// Job IDs are timestamp-based, so lexicographically larger = more recent
		sort.Slice(runningJobs, func(i, j int) bool {
			return runningJobs[i].jobID > runningJobs[j].jobID
		})

		// Cancel jobs starting from most recent
		cancelled := 0
		for _, rj := range runningJobs {
			if cancelled >= workersToStop {
				break
			}

			// CancelAndStop waits for worker to finish (wg.Wait)
			rj.worker.CancelAndStop()

			// Worker is done. Job left as "running" by shutdown path.
			// Safe to requeue now - moves to front of pending queue.
			if err := p.queue.Requeue(rj.jobID); err != nil {
				logger.Warn("Failed to requeue job during resize", "job_id", rj.jobID, "error", err)
			}

			// Remove this worker from the pool
			for j, w := range p.workers {
				if w == rj.worker {
					p.workers = append(p.workers[:j], p.workers[j+1:]...)
					break
				}
			}
			cancelled++
		}

		// If we still need to remove more workers (idle ones), remove from end
		for len(p.workers) > n {
			w := p.workers[len(p.workers)-1]
			p.workers = p.workers[:len(p.workers)-1]
			w.CancelAndStop()
		}
	}

	// Update config
	p.cfg.Workers = n
}

// SetAnalysisLimit updates the maximum concurrent VMAF analyses.
// This is independent of worker count since VMAF is CPU-intensive.
// Unlike worker resize, running analyses are NOT cancelled - they complete
// and the new limit takes effect for subsequent analyses.
func (p *WorkerPool) SetAnalysisLimit(n int) {
	n = ClampAnalysisCount(n)

	p.analysisMu.Lock()
	old := p.analysisLimit
	p.analysisLimit = n
	current := p.analysisCount
	p.analysisMu.Unlock()

	// Update config
	p.cfg.MaxConcurrentAnalyses = n

	if old != n {
		logger.Info("Analysis limit changed",
			"old", old,
			"new", n,
			"currently_running", current)
	}
}

// WorkerCount returns the current number of workers
func (p *WorkerPool) WorkerCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.workers)
}

// IsPaused returns whether job processing is paused
func (p *WorkerPool) IsPaused() bool {
	p.pausedMu.RLock()
	defer p.pausedMu.RUnlock()
	return p.paused
}

// Pause prevents new jobs from starting. Jobs already running are left to
// finish normally — Pause does NOT cancel in-progress encodes. (An earlier
// version cancelled and requeued running jobs here, which killed the
// in-flight ffmpeg process on every pause; that behavior belongs to a hard
// stop, not a pause, and callers expecting "pause lets the current job
// finish" were getting a cancelled job instead.) Returns the number of jobs
// currently running, which will complete before the pipeline goes idle.
func (p *WorkerPool) Pause() int {
	p.pausedMu.Lock()
	p.paused = true
	p.pausedMu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, w := range p.workers {
		w.currentJobMu.Lock()
		if w.currentJob != nil {
			count++
		}
		w.currentJobMu.Unlock()
	}
	return count
}

// Unpause allows workers to pick up jobs again
func (p *WorkerPool) Unpause() {
	p.pausedMu.Lock()
	p.paused = false
	p.pausedMu.Unlock()
}

// StopAll cancels all in-progress jobs and pauses the queue so nothing new
// starts automatically afterward. Pending jobs are left untouched — only
// running jobs are interrupted. Returns the jobs that were cancelled so
// callers can drive a file-disposal prompt per stopped file.
func (p *WorkerPool) StopAll() []*Job {
	p.mu.Lock()
	workers := make([]*Worker, len(p.workers))
	copy(workers, p.workers)
	p.mu.Unlock()

	var stopped []*Job
	for _, w := range workers {
		w.currentJobMu.Lock()
		job := w.currentJob
		w.currentJobMu.Unlock()
		if job == nil {
			continue
		}

		w.CancelCurrentJob(job.ID)
		if err := p.queue.CancelJob(job.ID); err != nil {
			logger.Warn("Failed to mark job cancelled during StopAll", "job_id", job.ID, "error", err)
		}
		if j := p.queue.Get(job.ID); j != nil {
			stopped = append(stopped, j.Copy())
		}
	}

	p.Pause()
	return stopped
}

// Start starts the worker's processing loop
func (w *Worker) Start(parentCtx context.Context) {
	w.ctx, w.cancel = context.WithCancel(parentCtx)
	w.wg.Add(1)

	go w.run()
}

// Stop stops the worker
func (w *Worker) Stop() {
	w.cancel()
	w.wg.Wait()
}

// run is the main worker loop
func (w *Worker) run() {
	defer w.wg.Done()

	for {
		select {
		case <-w.ctx.Done():
			return
		default:
			// Check if paused (user clicked Stop)
			if w.pool.IsPaused() {
				select {
				case <-w.ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
					continue
				}
			}

			// Check if schedule allows transcoding
			if !w.isScheduleAllowed() {
				select {
				case <-w.ctx.Done():
					return
				case <-time.After(30 * time.Second):
					continue
				}
			}

			// Try to get next job
			job := w.queue.GetNext()
			if job == nil {
				// No jobs available, wait a bit
				select {
				case <-w.ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
					continue
				}
			}

			// Process the job
			w.processJob(job)
		}
	}
}

// isScheduleAllowed checks if the current time is within the allowed schedule
func (w *Worker) isScheduleAllowed() bool {
	if !w.cfg.ScheduleEnabled {
		return true
	}

	hour := time.Now().Hour()
	start := w.cfg.ScheduleStartHour
	end := w.cfg.ScheduleEndHour

	// Handle overnight windows (e.g., 22:00 to 06:00)
	if start > end {
		return hour >= start || hour < end
	}

	// Handle daytime windows (e.g., 09:00 to 17:00)
	return hour >= start && hour < end
}

// tryEncoderFallbacks attempts to transcode using fallback encoders after the primary encoder failed.
// It tries each fallback encoder with HW decode (if appropriate), then SW decode, before moving to the next.
//
// Parameters:
//   - priorError: the error from the failed primary encoder (preserved if no fallbacks work)
//   - job, preset, etc: transcode parameters
//
// Returns the successful result, or priorError if all fallbacks fail.
func (w *Worker) tryEncoderFallbacks(
	jobCtx context.Context,
	job *Job,
	preset *ffmpeg.Preset,
	tempPath string,
	duration time.Duration,
	qualityHEVC, qualityAV1 int,
	qualityMod float64,
	totalFrames int64,
	tonemapParams *ffmpeg.TonemapParams,
	priorError error,
	subtitleIndices []int,
	subtitleConvertIndices []int,
	outputFmt string,
) (*ffmpeg.TranscodeResult, error) {
	currentEncoder := preset.Encoder
	lastError := priorError

	for {
		// Check for cancellation before trying next fallback
		if jobCtx.Err() == context.Canceled {
			return nil, context.Canceled
		}

		fallback := ffmpeg.GetFallbackEncoder(currentEncoder, preset.Codec)
		if fallback == nil {
			// No more fallbacks available - return the last error we saw
			return nil, lastError
		}

		logger.Warn("Encoder failed, trying fallback",
			"job_id", job.ID,
			"failed_encoder", currentEncoder,
			"fallback_encoder", fallback.Accel)

		// Create fallback preset
		fallbackPreset := preset.WithEncoder(fallback.Accel)

		// Recompute whether this fallback encoder needs software decode
		// (each encoder has different decode capabilities)
		fallbackNeedsSWDecode := ffmpeg.RequiresSoftwareDecode(
			job.VideoCodec, job.Profile, job.BitDepth, fallback.Accel)

		// Try with HW decode first (unless this encoder requires SW decode)
		if !fallbackNeedsSWDecode {
			result, err := w.attemptTranscode(jobCtx, job, fallbackPreset, tempPath,
				duration, qualityHEVC, qualityAV1, qualityMod, totalFrames, tonemapParams, false, subtitleIndices, subtitleConvertIndices, outputFmt)

			if err == nil {
				logger.Info("Fallback encoder succeeded", "job_id", job.ID, "encoder", fallback.Accel)
				return result, nil
			}

			if jobCtx.Err() == context.Canceled {
				return nil, context.Canceled
			}

			lastError = err
		}

		// Try SW decode with fallback encoder (unless it's software encoder - no point)
		if shouldRetryWithSoftwareDecode(fallback.Accel) {
			result, err := w.attemptTranscode(jobCtx, job, fallbackPreset, tempPath,
				duration, qualityHEVC, qualityAV1, qualityMod, totalFrames, tonemapParams, true, subtitleIndices, subtitleConvertIndices, outputFmt)

			if err == nil {
				logger.Info("Fallback encoder succeeded with SW decode", "job_id", job.ID, "encoder", fallback.Accel)
				return result, nil
			}

			if jobCtx.Err() == context.Canceled {
				return nil, context.Canceled
			}

			lastError = err
		}

		// This fallback also failed, try next
		currentEncoder = fallback.Accel
	}
}

// attemptTranscode runs a single transcode attempt with a fresh progress channel.
// This helper centralizes progress channel creation and forwarding.
func (w *Worker) attemptTranscode(
	jobCtx context.Context,
	job *Job,
	preset *ffmpeg.Preset,
	tempPath string,
	duration time.Duration,
	qualityHEVC, qualityAV1 int,
	qualityMod float64,
	totalFrames int64,
	tonemapParams *ffmpeg.TonemapParams,
	softwareDecode bool,
	subtitleIndices []int,
	subtitleConvertIndices []int,
	outputFmt string,
) (*ffmpeg.TranscodeResult, error) {
	// Create fresh progress channel (Transcode closes it when done)
	progressCh := make(chan ffmpeg.Progress, 10)
	go func() {
		for progress := range progressCh {
			eta := util.FormatDuration(progress.ETA)
			w.queue.UpdateProgress(job.ID, progress.Percent, progress.Speed, eta)
		}
	}()

	return w.transcoder.Transcode(jobCtx, job.InputPath, tempPath,
		preset, duration, job.Bitrate, job.Width, job.Height,
		qualityHEVC, qualityAV1, qualityMod, totalFrames, progressCh,
		softwareDecode, outputFmt, tonemapParams, subtitleIndices, subtitleConvertIndices)
}

// processJob handles a single transcoding job
func (w *Worker) processJob(job *Job) {
	startTime := time.Now()

	// Create a cancellable context for this job
	jobCtx, jobCancel := context.WithCancel(w.ctx)
	defer jobCancel()

	w.currentJobMu.Lock()
	w.currentJob = job
	w.jobCancel = jobCancel
	w.jobDone = make(chan struct{})
	w.currentJobMu.Unlock()

	defer func() {
		w.currentJobMu.Lock()
		w.currentJob = nil
		w.jobCancel = nil
		if w.jobDone != nil {
			close(w.jobDone)
			w.jobDone = nil
		}
		w.currentJobMu.Unlock()
	}()

	// Get the preset
	preset := ffmpeg.GetPreset(job.PresetID)
	if preset == nil {
		logger.Error("Job failed", "job_id", job.ID, "error", "unknown preset", "preset", job.PresetID)
		_ = w.queue.FailJob(job.ID, fmt.Sprintf("unknown preset: %s", job.PresetID))
		return
	}

	// Apply speed preset: per-job override takes precedence over global config.
	speed := w.cfg.EncoderSpeed
	if job.OverrideSpeed != "" {
		speed = job.OverrideSpeed
	}
	if speed != "" {
		preset = preset.WithSpeedPreset(speed)
	}

	// Resolve output container: per-job override takes precedence over global config.
	cfgFmt := w.cfg.OutputFormat
	if job.OverrideOutputFormat != "" {
		cfgFmt = job.OverrideOutputFormat
	}
	outputFmt := ffmpeg.ResolveOutputFormat(job.InputPath, cfgFmt)

	// Build temp output path
	tempDir := w.cfg.GetTempDir()
	tempPath := ffmpeg.BuildTempPath(job.InputPath, tempDir, outputFmt)

	// Mark job as started (first worker to call this wins)
	if err := w.queue.StartJob(job.ID, tempPath); err != nil {
		// Another worker claimed this job, or it was cancelled
		return
	}

	logger.Info("Job started", "job_id", job.ID, "file", job.InputPath, "preset", job.PresetID)

	// Initialize quality settings (may be overridden by SmartShrink analysis)
	qualityHEVC := w.cfg.QualityHEVC
	qualityAV1 := w.cfg.QualityAV1
	var qualityMod float64
	// Set by SmartShrink analysis; consumed by the size-retry loop below to
	// apply tolerance-based stepping (relative to this ceiling) instead of
	// the tier's absolute threshold when the content has a hard VMAF ceiling
	// it can never clear regardless of CRF.
	var smartShrinkBestEffort bool
	var smartShrinkVMafCeiling float64
	// Set only in adaptive-target mode; consumed by both the size-retry loop
	// (as the real threshold to push toward) and the post-encode verification
	// step below.
	var smartShrinkEffectiveThreshold float64

	// Per-job CRF override takes precedence over global config for Compress presets.
	if job.OverrideCRF > 0 && !preset.IsSmartShrink {
		switch preset.Codec {
		case ffmpeg.CodecHEVC:
			qualityHEVC = job.OverrideCRF
		case ffmpeg.CodecAV1:
			qualityAV1 = job.OverrideCRF
		}
	}

	// Check if this is a SmartShrink preset
	if preset.IsSmartShrink {
		analysisResult, err := w.pool.runSmartShrinkAnalysis(jobCtx, job, preset)
		shouldSkip := analysisResult.ShouldSkip
		skipReason := analysisResult.SkipReason
		selectedCRF := analysisResult.SelectedCRF
		vmafScore := analysisResult.VMafScore
		qualityMod = analysisResult.QualityMod
		smartShrinkBestEffort = analysisResult.BestEffort
		smartShrinkVMafCeiling = vmafScore
		smartShrinkEffectiveThreshold = analysisResult.EffectiveThreshold
		if err != nil {
			// Check if context was cancelled (user cancel or shutdown)
			if jobCtx.Err() != nil {
				// Job will be handled appropriately:
				// - User cancel: jobCtx cancelled but w.ctx still active
				// - Shutdown: w.ctx also cancelled, job left as running for restart
				if w.ctx.Err() == nil {
					logger.Info("Job cancelled during analysis", "job_id", job.ID)
					_ = w.queue.CancelJob(job.ID)
				} else {
					logger.Info("Job interrupted by shutdown during analysis", "job_id", job.ID)
				}
				return
			}
			logger.Error("SmartShrink analysis failed", "job_id", job.ID, "error", err.Error())
			_ = w.queue.FailJob(job.ID, err.Error())
			return
		}

		if shouldSkip {
			logger.Info("Job skipped by SmartShrink", "job_id", job.ID, "reason", skipReason)
			_ = w.queue.SkipJob(job.ID, skipReason)
			return
		}

		// Store VMAF results
		_ = w.queue.UpdateJobVMAFResult(job.ID, vmafScore, selectedCRF, qualityMod)

		// Update phase to encoding
		_ = w.queue.UpdateJobPhase(job.ID, PhaseEncoding)

		// Set quality overrides for transcode
		if selectedCRF > 0 {
			qualityHEVC = selectedCRF
			qualityAV1 = selectedCRF
		}
		if qualityMod > 0 {
			logger.Info("SmartShrink selected quality modifier",
				"job_id", job.ID,
				"quality_mod", qualityMod,
			)
		}

		logger.Info("SmartShrink analysis complete",
			"job_id", job.ID,
			"vmaf_score", vmafScore,
			"selected_crf", selectedCRF,
			"adaptive", w.cfg.SmartShrinkAdaptiveTarget,
			"ceiling_vmaf", analysisResult.CeilingVMAF,
			"effective_threshold", smartShrinkEffectiveThreshold,
		)
	}

	// Fixed Reduction mode: find the CRF that achieves the target size reduction
	if !preset.IsSmartShrink && w.cfg.TranscodeMode == "fixed_reduction" {
		var shouldSkip bool
		var skipReason string
		var foundCRF int
		var frErr error
		shouldSkip, skipReason, foundCRF, frErr = w.pool.runFixedReductionAnalysis(jobCtx, job, preset, w.cfg.TargetReductionPct)
		if frErr != nil {
			if jobCtx.Err() != nil {
				if w.ctx.Err() == nil {
					_ = w.queue.CancelJob(job.ID)
				}
				return
			}
			logger.Error("Fixed reduction analysis failed", "job_id", job.ID, "error", frErr)
			_ = w.queue.FailJob(job.ID, frErr.Error())
			return
		}
		if shouldSkip {
			logger.Info("Fixed reduction: target unreachable", "job_id", job.ID, "reason", skipReason)
			_ = w.queue.FailJob(job.ID, skipReason)
			w.queue.SendToReviewQueue(job.ID, job.InputPath, filepath.Base(job.InputPath), skipReason, "", "encode_failure")
			return
		}
		if foundCRF > 0 {
			qualityHEVC = foundCRF
			qualityAV1 = foundCRF
		}
		_ = w.queue.UpdateJobPhase(job.ID, PhaseEncoding)
	}

	// Create progress channel
	progressCh := make(chan ffmpeg.Progress, 10)

	// Start progress forwarding
	go func() {
		for progress := range progressCh {
			eta := util.FormatDuration(progress.ETA)
			w.queue.UpdateProgress(job.ID, progress.Percent, progress.Speed, eta)
		}
	}()

	// Run the transcode
	duration := time.Duration(job.Duration) * time.Millisecond
	// Calculate total frames for frame-based progress fallback (VAAPI reports N/A for time)
	totalFrames := int64(float64(job.Duration) / 1000.0 * job.FrameRate)

	// Proactive check: does this file require software decode?
	// This detects known-unsupported formats (e.g., H.264 10-bit) before wasting time on a failed attempt
	useSoftwareDecode := ffmpeg.RequiresSoftwareDecode(job.VideoCodec, job.Profile, job.BitDepth, preset.Encoder)
	if useSoftwareDecode {
		logger.Debug("Using software decode for unsupported codec/profile",
			"job_id", job.ID,
			"codec", job.VideoCodec,
			"profile", job.Profile,
			"bit_depth", job.BitDepth,
		)
	}

	// Set up HDR tonemapping if enabled and source is HDR
	var tonemapParams *ffmpeg.TonemapParams
	if job.IsHDR && w.cfg.TonemapHDR {
		tonemapParams = &ffmpeg.TonemapParams{
			IsHDR:         true,
			EnableTonemap: true,
			Algorithm:     w.cfg.TonemapAlgorithm,
		}
		logger.Debug("HDR tonemapping enabled",
			"job_id", job.ID,
			"algorithm", w.cfg.TonemapAlgorithm,
		)
	}

	// Filter subtitle streams to only those the output container can accept.
	// MKV supports most codecs natively; MP4 requires text-only (converted to mov_text).
	// Image-based subs (PGS, VOBSUB, DVB) are dropped for MP4 since ffmpeg cannot
	// convert them to mov_text and will error if asked to.
	var subtitleIndices []int        // nil = map all (default)
	var subtitleConvertIndices []int // mov_text→srt streams for MKV output
	if outputFmt == "mkv" || outputFmt == "mp4" {
		probeCtx, probeCancel := context.WithTimeout(jobCtx, 10*time.Second)
		subtitleStreams, err := w.prober.ProbeSubtitles(probeCtx, job.InputPath)
		probeCancel()

		if err != nil {
			logger.Warn("Failed to probe subtitles, using default mapping",
				"job_id", job.ID, "error", err)
			// subtitleIndices stays nil = map all (fallback to prior behavior).
			// This preserves subtitles if probe fails, but may still fail on
			// incompatible codecs. Better than silently dropping all subtitles.
		} else if len(subtitleStreams) > 0 {
			var compatible []int
			var convert []int
			var dropped []string
			if outputFmt == "mp4" {
				compatible, dropped = ffmpeg.FilterMP4Compatible(subtitleStreams)
			} else {
				compatible, convert, dropped = ffmpeg.FilterMKVSubtitles(subtitleStreams)
				subtitleConvertIndices = convert
				if len(convert) > 0 {
					logger.Info("Converting mov_text subtitle streams to subrip for MKV",
						"job_id", job.ID,
						"streams", convert)
				}
			}
			if len(dropped) > 0 {
				logger.Warn("Dropping incompatible subtitle streams",
					"job_id", job.ID,
					"dropped", dropped,
					"format", outputFmt)
			}
			subtitleIndices = compatible
		}
	}

	result, err := w.transcoder.Transcode(jobCtx, job.InputPath, tempPath, preset, duration, job.Bitrate, job.Width, job.Height, qualityHEVC, qualityAV1, qualityMod, totalFrames, progressCh, useSoftwareDecode, outputFmt, tonemapParams, subtitleIndices, subtitleConvertIndices)

	// Recovery strategies for hardware encoder failures
	if err != nil && jobCtx.Err() != context.Canceled && preset.Encoder != ffmpeg.HWAccelNone {
		// Strategy 1: If we used HW decode, retry with SW decode (same encoder)
		if !useSoftwareDecode && shouldRetryWithSoftwareDecode(preset.Encoder) {
			logger.Warn("Hardware transcode failed, retrying with software decode",
				"job_id", job.ID, "error", err.Error())

			result, err = w.attemptTranscode(jobCtx, job, preset, tempPath,
				duration, qualityHEVC, qualityAV1, qualityMod, totalFrames, tonemapParams, true, subtitleIndices, subtitleConvertIndices, outputFmt)

			if err == nil {
				logger.Info("Software decode fallback succeeded", "job_id", job.ID)
			}
		}

		// Strategy 2: Try fallback encoders (only if still failing)
		if err != nil && jobCtx.Err() != context.Canceled {
			logger.Warn("Primary encoder failed, trying fallback encoders",
				"job_id", job.ID, "encoder", preset.Encoder, "error", err.Error())

			result, err = w.tryEncoderFallbacks(jobCtx, job, preset, tempPath,
				duration, qualityHEVC, qualityAV1, qualityMod, totalFrames, tonemapParams, err, subtitleIndices, subtitleConvertIndices, outputFmt)
		}
	}

	// Handle cancellation (could happen at any point above)
	if jobCtx.Err() == context.Canceled {
		os.Remove(tempPath)
		if w.ctx.Err() != context.Canceled && job.Status == StatusRunning {
			logger.Info("Job cancelled", "job_id", job.ID)
			_ = w.queue.CancelJob(job.ID)
		} else if w.ctx.Err() == context.Canceled {
			logger.Info("Job interrupted by shutdown", "job_id", job.ID)
		}
		return
	}

	// Handle final failure (after all recovery strategies exhausted)
	if err != nil {
		os.Remove(tempPath)
		logger.Error("Job failed", "job_id", job.ID, "error", err.Error())
		_ = w.queue.FailJob(job.ID, err.Error())
		return
	}

	// SmartShrink retry loop: attempt to achieve 40% file-size reduction target
	if result != nil && preset.IsSmartShrink {
		const sizeTarget = 0.60 // output must be <= 60% of source (40% reduction)
		inputSize := result.InputSize

		if float64(result.OutputSize) > float64(inputSize)*sizeTarget {
			qRange := ffmpeg.GetQualityRange(preset.Encoder, preset.Codec)
			threshold := getSmartShrinkThreshold(job.SmartShrinkQuality)
			if w.cfg.SmartShrinkAdaptiveTarget && smartShrinkEffectiveThreshold > 0 {
				// Adaptive mode already computed the real achievable target
				// during phase-1 analysis (min(tier_threshold, ceiling-margin)).
				// Push retries toward that instead of the raw tier threshold,
				// which the content may never be able to clear.
				threshold = smartShrinkEffectiveThreshold
			}
			bestResult := result
			bestCRF := qualityHEVC
			currentCRF := qualityHEVC
			if qualityAV1 > 0 && currentCRF == 0 {
				currentCRF = qualityAV1
				bestCRF = currentCRF
			}

			if smartShrinkBestEffort {
				// Phase-1 analysis never found a CRF clearing the tier's VMAF
				// threshold for this content (a hard quality ceiling, e.g. from
				// film grain/video noise) — comparing further steps against that
				// absolute threshold would reject everything. Fall back to
				// tolerance-based stepping relative to the ceiling already found,
				// to claim any size savings that don't cost additional quality.
				logger.Info("SmartShrink: quality tier unreachable for this content, falling back to closest-achievable-quality size optimization",
					"job_id", job.ID, "ceiling_vmaf", smartShrinkVMafCeiling, "tier_threshold", threshold)
			}

			for jobCtx.Err() == nil {
				currentCRF += 2
				if currentCRF > qRange.Max {
					break
				}

				// Quick sample VMAF check at new CRF
				sampleScore, checkErr := w.quickSampleVMAF(jobCtx, job, preset, currentCRF)
				if checkErr != nil {
					logger.Warn("SmartShrink retry VMAF check failed", "job_id", job.ID, "error", checkErr)
					break
				}

				if smartShrinkBestEffort {
					if smartShrinkVMafCeiling-sampleScore > smartShrinkFallbackTolerance {
						logger.Info("SmartShrink fallback: additional compression would exceed quality tolerance",
							"job_id", job.ID, "crf", currentCRF, "vmaf", sampleScore, "ceiling", smartShrinkVMafCeiling)
						break
					}
				} else if sampleScore < threshold {
					logger.Info("SmartShrink retry: VMAF would fall below threshold",
						"job_id", job.ID, "crf", currentCRF, "vmaf", sampleScore, "threshold", threshold)
					break
				}

				logger.Info("SmartShrink retry: re-encoding at higher CRF", "job_id", job.ID, "crf", currentCRF)
				_ = w.queue.UpdateJobPhase(job.ID, PhaseEncoding)

				// Encode retries to a separate path rather than overwriting tempPath
				// directly: a retry that fails or scores worse must not destroy the
				// currently-best output, which finalization below will use.
				retryTempPath := tempPath + ".retry"
				os.Remove(retryTempPath)

				retryResult, retryErr := w.attemptTranscode(jobCtx, job, preset, retryTempPath,
					duration, currentCRF, currentCRF, qualityMod, totalFrames, tonemapParams, useSoftwareDecode, subtitleIndices, subtitleConvertIndices, outputFmt)
				if retryErr != nil {
					logger.Warn("SmartShrink retry encode failed", "job_id", job.ID, "error", retryErr)
					os.Remove(retryTempPath)
					break
				}

				if retryResult.OutputSize < bestResult.OutputSize {
					os.Remove(tempPath)
					if renameErr := os.Rename(retryTempPath, tempPath); renameErr != nil {
						logger.Warn("SmartShrink retry: failed to promote retry output", "job_id", job.ID, "error", renameErr)
						os.Remove(retryTempPath)
						break
					}
					bestResult = retryResult
					bestCRF = currentCRF
				} else {
					os.Remove(retryTempPath)
				}
				if float64(retryResult.OutputSize) <= float64(inputSize)*sizeTarget {
					break // achieved 40% reduction target
				}
			}

			// A retry can fail because the job's context was cancelled (e.g. the
			// user paused the queue mid-retry-encode, which kills the in-flight
			// ffmpeg process and produces an ffmpeg error indistinguishable from a
			// genuine encode failure at the retryErr check above). WorkerPool.Pause()
			// has already requeued this job, so falling through to finalize/Review-
			// Queue logic here would race with whoever picks it up next. Handle it
			// the same way the initial-encode cancellation check earlier in this
			// function does, instead of treating it as a normal retry-loop exit.
			if jobCtx.Err() == context.Canceled {
				os.Remove(tempPath)
				if w.ctx.Err() != context.Canceled && job.Status == StatusRunning {
					logger.Info("Job cancelled", "job_id", job.ID)
					_ = w.queue.CancelJob(job.ID)
				} else if w.ctx.Err() == context.Canceled {
					logger.Info("Job interrupted by shutdown", "job_id", job.ID)
				}
				return
			}

			result = bestResult

			if smartShrinkBestEffort && float64(result.OutputSize) < float64(inputSize) {
				logger.Info("SmartShrink: accepted best-achievable-quality fallback",
					"job_id", job.ID, "crf", bestCRF, "vmaf_ceiling", smartShrinkVMafCeiling,
					"tier_threshold", threshold, "output_size", util.FormatBytes(result.OutputSize),
					"input_size", util.FormatBytes(inputSize))
			}

			// If best result is still >= source: no viable encode, route to Review Queue
			if float64(result.OutputSize) >= float64(inputSize) {
				os.Remove(tempPath)
				reason := fmt.Sprintf(
					"no viable encode found within quality constraints: best attempt was %.0f%% of original size (crf/cq=%d, output=%s, input=%s)",
					float64(result.OutputSize)/float64(inputSize)*100, bestCRF,
					util.FormatBytes(result.OutputSize), util.FormatBytes(inputSize))
				logger.Warn("SmartShrink: no viable encode", "job_id", job.ID,
					"crf", bestCRF, "output_size", util.FormatBytes(result.OutputSize),
					"input_size", util.FormatBytes(inputSize))
				_ = w.queue.FailJob(job.ID, reason)
				// job.LibraryPath, when set, already carries the metadata-corrected name
				// (resolved during intake before this job was enqueued); job.InputPath's
				// basename is still the raw, possibly-uncorrected source name.
				correctedName := filepath.Base(job.InputPath)
				if job.LibraryPath != "" {
					correctedName = filepath.Base(job.LibraryPath)
				}
				w.queue.SendToReviewQueue(job.ID, job.InputPath, correctedName, reason, "", "encode_failure")
				return
			}
		}
	}

	// Check if transcoded file is larger than original
	if result.OutputSize >= job.InputSize && !w.cfg.KeepLargerFiles {
		// Delete the temp file and skip the job (not fail - this is expected behavior)
		os.Remove(tempPath)
		logger.Warn("Job skipped - output larger than input", "job_id", job.ID, "input_size", util.FormatBytes(job.InputSize), "output_size", util.FormatBytes(result.OutputSize))
		_ = w.queue.SkipJob(job.ID, fmt.Sprintf("Output larger than original (%s > %s)",
			util.FormatBytes(result.OutputSize), util.FormatBytes(job.InputSize)))
		return
	} else if result.OutputSize >= job.InputSize {
		logger.Warn("Output larger than input but keeping (keep_larger_files enabled)", "job_id", job.ID, "input_size", util.FormatBytes(job.InputSize), "output_size", util.FormatBytes(result.OutputSize))
	}

	// Finalize the transcode (handle original file)
	replace := w.cfg.OriginalHandling == "replace"
	finalPath, err := ffmpeg.FinalizeTranscode(job.InputPath, tempPath, outputFmt, replace, w.cfg.UseCompletedDir)
	if err != nil {
		// Try to clean up
		os.Remove(tempPath)
		logger.Error("Job failed - finalization error", "job_id", job.ID, "error", err.Error())
		_ = w.queue.FailJob(job.ID, fmt.Sprintf("failed to finalize: %v", err))
		return
	}

	// Post-encode library move for intake pipeline jobs.
	// SafeMove uses a temp-name strategy so media servers never see a partial file.
	if job.LibraryPath != "" {
		// FinalizeTranscode writes the encoded output next to job.InputPath. When
		// InputPath is already the library file itself (e.g. a Review Queue
		// "Re-encode Custom" resubmit whose OriginalPath is the in-library file
		// being replaced) and OriginalHandling=="replace", finalPath and
		// job.LibraryPath resolve to the identical path — the replace already
		// happened in-place inside FinalizeTranscode. Treating that as a
		// pre-existing "duplicate" at this point would be comparing the freshly
		// written file to itself, so skip the duplicate check and the move.
		if samePath(finalPath, job.LibraryPath) {
			logger.Info("Post-encode library move complete (in-place replace)", "job_id", job.ID, "dst", job.LibraryPath)
			if w.pool.OnLibraryMoveComplete != nil {
				completedJob := job.Copy()
				completedJob.OutputPath = finalPath
				completedJob.OutputSize = result.OutputSize
				w.pool.OnLibraryMoveComplete(completedJob)
			}
		} else if _, statErr := os.Stat(job.LibraryPath); statErr == nil {
			// Check for a pre-existing file at the destination before moving.
			incomingInfo, existingInfo := probePostEncodeDuplicate(jobCtx, w.prober, finalPath, job.LibraryPath)

			decision, decisionReason := upgrade.Review, ""
			if w.cfg.Intake.DuplicateResolution != "manual" {
				decision, decisionReason = upgrade.Decide(incomingInfo.toUpgradeInfo(), existingInfo.toUpgradeInfo(), w.cfg.Intake.DuplicateBitrateUpgradeThreshold)
			}

			// Any automatic discard goes to the discard folder, never a hard
			// delete. If that move fails, fall back to the Review Queue.
			discardDir := w.cfg.Intake.EffectiveDiscardFolder()
			var discarded string
			switch decision {
			case upgrade.Keep, upgrade.Replace:
				src := finalPath
				if decision == upgrade.Replace {
					src = job.LibraryPath
				}
				var discardErr error
				if discarded, discardErr = util.MoveToDiscard(src, discardDir); discardErr != nil {
					logger.Warn("Post-encode: auto-resolve discard move failed, queuing for review",
						"job_id", job.ID, "src", src, "error", discardErr)
					decisionReason = fmt.Sprintf("duplicate auto-resolve (%s) could not move %s to the discard folder: %v", decisionReason, src, discardErr)
					decision = upgrade.Review
				}
			}

			switch decision {
			case upgrade.Keep:
				logger.Info("Post-encode library move: duplicate auto-resolved, keeping existing library file",
					"job_id", job.ID, "dst", job.LibraryPath, "reason", decisionReason, "discarded", discarded)
				_ = w.queue.FailJob(job.ID, "duplicate auto-resolved: kept existing library file ("+decisionReason+"); encoded file moved to "+discarded)
				return
			case upgrade.Replace:
				logger.Info("Post-encode library move: duplicate auto-resolved, replacing existing library file",
					"job_id", job.ID, "dst", job.LibraryPath, "reason", decisionReason, "discarded", discarded)
				if moveErr := util.SafeMove(finalPath, job.LibraryPath); moveErr != nil {
					reason := fmt.Sprintf("post-encode move failed: %v; the library file it was replacing was moved to %s", moveErr, discarded)
					logger.Error("Post-encode library move failed", "job_id", job.ID, "src", finalPath, "dst", job.LibraryPath, "error", moveErr)
					_ = w.queue.FailJob(job.ID, reason)
					w.queue.SendToReviewQueue(job.ID, finalPath, filepath.Base(job.LibraryPath), reason, "", "system_failure")
					return
				}
				finalPath = job.LibraryPath
				if w.pool.OnLibraryMoveComplete != nil {
					completedJob := job.Copy()
					completedJob.OutputPath = finalPath
					completedJob.OutputSize = result.OutputSize
					w.pool.OnLibraryMoveComplete(completedJob)
				}
			default:
				reason := fmt.Sprintf("duplicate: file already exists at destination %s", job.LibraryPath)
				if decisionReason != "" {
					reason += " — " + decisionReason
				}
				logger.Warn("Post-encode library move: duplicate at destination, queuing for review",
					"job_id", job.ID, "dst", job.LibraryPath)
				dupInfoJSON := buildPostEncodeDuplicateJSON(incomingInfo, existingInfo)
				_ = w.queue.FailJob(job.ID, reason)
				// job.LibraryPath already carries the metadata-corrected name (set from
				// resolved title/year/season/episode during intake); filepath.Base(finalPath)
				// would still be the raw, possibly-uncorrected source name since transcoding
				// doesn't rename. Use the corrected name so a later "Re-encode Custom" re-parses
				// the correction instead of losing it.
				w.queue.SendDuplicateToReviewQueue(job.ID, finalPath, filepath.Base(job.LibraryPath), reason, "", dupInfoJSON, "duplicate")
				return
			}
		} else if moveErr := util.SafeMove(finalPath, job.LibraryPath); moveErr != nil {
			reason := fmt.Sprintf("post-encode move failed: %v", moveErr)
			logger.Error("Post-encode library move failed", "job_id", job.ID, "src", finalPath, "dst", job.LibraryPath, "error", moveErr)
			_ = w.queue.FailJob(job.ID, reason)
			w.queue.SendToReviewQueue(job.ID, finalPath, filepath.Base(job.LibraryPath), reason, "", "system_failure")
			return
		} else {
			logger.Info("Post-encode library move complete", "job_id", job.ID, "dst", job.LibraryPath)
			finalPath = job.LibraryPath
			if w.pool.OnLibraryMoveComplete != nil {
				completedJob := job.Copy()
				completedJob.OutputPath = finalPath
				completedJob.OutputSize = result.OutputSize
				w.pool.OnLibraryMoveComplete(completedJob)
			}
		}
	}

	// Invalidate cache for the output file so browser shows updated metadata
	if w.invalidateCache != nil {
		w.invalidateCache(finalPath)
		// Also invalidate the original path in case it was cached
		w.invalidateCache(job.InputPath)
	}

	// Calculate stats
	elapsed := time.Since(startTime)
	saved := job.InputSize - result.OutputSize

	logger.Info("Job complete", "job_id", job.ID, "duration", util.FormatDuration(elapsed), "saved", util.FormatBytes(saved))

	// Mark job complete
	_ = w.queue.CompleteJob(job.ID, finalPath, result.OutputSize)
}

// CancelCurrentJob cancels the job if it matches the given ID.
// Returns a channel that will be closed when the job finishes, or nil if job not found.
func (w *Worker) CancelCurrentJob(jobID string) <-chan struct{} {
	w.currentJobMu.Lock()
	defer w.currentJobMu.Unlock()

	if w.currentJob != nil && w.currentJob.ID == jobID && w.jobCancel != nil {
		w.jobCancel()
		return w.jobDone
	}
	return nil
}

// CancelAndStop cancels any current job and stops the worker immediately
func (w *Worker) CancelAndStop() {
	// First cancel any running job
	w.currentJobMu.Lock()
	if w.jobCancel != nil {
		w.jobCancel()
	}
	w.currentJobMu.Unlock()

	// Then stop the worker
	w.Stop()
}

// shouldRetryWithSoftwareDecode returns true if we should retry with software decode.
// Simple rule: if using a hardware encoder and the transcode failed, try software decode once.
// This catches all hardware failures (initialization, mid-stream, EOF issues) without
// fragile pattern matching on error messages.
//
// Note: Jellyfin doesn't even have automatic retry (Issue #2314 was closed without implementation).
// Our approach is more robust - we always try software decode fallback once.
func shouldRetryWithSoftwareDecode(encoder ffmpeg.HWAccel) bool {
	// Software encoder has no hardware decode to fall back from
	return encoder != ffmpeg.HWAccelNone
}

// smartShrinkAnalysisResult holds the outcome of runSmartShrinkAnalysis.
type smartShrinkAnalysisResult struct {
	ShouldSkip  bool
	SkipReason  string
	SelectedCRF int
	QualityMod  float64
	VMafScore   float64
	// BestEffort is true when no CRF cleared the tier's VMAF threshold —
	// VMafScore is then the best achievable ceiling, not a threshold-clearing
	// score.
	BestEffort bool
	// CeilingVMAF and EffectiveThreshold are only set when adaptive-target
	// mode is enabled (see AdaptiveBinarySearch).
	CeilingVMAF        float64
	EffectiveThreshold float64
}

// runSmartShrinkAnalysis performs VMAF analysis and returns the optimal quality settings.
func (wp *WorkerPool) runSmartShrinkAnalysis(ctx context.Context, job *Job, preset *ffmpeg.Preset) (smartShrinkAnalysisResult, error) {
	// SmartShrink does not support HDR content — VMAF is validated for SDR only.
	// Check before acquiring analysis slot so HDR jobs don't block SDR analyses.
	if job.IsHDR {
		return smartShrinkAnalysisResult{ShouldSkip: true, SkipReason: "SmartShrink does not support HDR content. Use a Compress preset or tonemap to SDR first"}, nil
	}

	// AV1 sources already compress better than HEVC/AVC at comparable quality,
	// so a SmartShrink re-encode usually can't beat the original size. Skip
	// straight to Review Queue when configured to do so, rather than burning
	// VMAF-analysis time on an encode that will likely be rejected anyway.
	if wp.cfg.SkipSmartShrinkForAV1 && strings.EqualFold(job.VideoCodec, "av1") {
		return smartShrinkAnalysisResult{ShouldSkip: true, SkipReason: "Source is already AV1; SmartShrink skipped (skip_smartshrink_for_av1 enabled)"}, nil
	}

	// Update phase immediately so UI shows "Analyzing" while waiting for slot
	_ = wp.queue.UpdateJobPhase(job.ID, PhaseAnalyzing)

	// Acquire analysis slot (limited to prevent CPU saturation from concurrent VMAF)
	for {
		wp.analysisMu.Lock()
		if wp.analysisCount < wp.analysisLimit {
			wp.analysisCount++
			wp.analysisMu.Unlock()
			break
		}
		wp.analysisMu.Unlock()

		// At limit, wait with context check
		select {
		case <-ctx.Done():
			return smartShrinkAnalysisResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
			// Retry
		}
	}

	defer func() {
		wp.analysisMu.Lock()
		wp.analysisCount--
		wp.analysisMu.Unlock()
	}()

	// Check video duration
	duration := time.Duration(job.Duration) * time.Millisecond
	if duration < 5*time.Second {
		return smartShrinkAnalysisResult{ShouldSkip: true, SkipReason: "Video too short for analysis"}, nil
	}

	// Get quality range for this encoder
	qRange := ffmpeg.GetQualityRange(preset.Encoder, preset.Codec)

	tempDir := wp.cfg.GetTempDir()

	// Get threshold from job's quality tier
	threshold := getSmartShrinkThreshold(job.SmartShrinkQuality)

	// Create analyzer
	analyzer := vmaf.NewAnalyzer(wp.cfg.FFmpegPath, tempDir)
	analyzer.SampleCount = wp.cfg.VMafSampleCount
	analyzer.Adaptive = wp.cfg.SmartShrinkAdaptiveTarget

	// Determine VMAF encoder: override main preset if configured
	vmafPreset := preset
	if wp.cfg.VMafEncoder == "libx265" {
		// Force CPU software encoder for VMAF sampling
		vmafPreset = preset.WithEncoder(ffmpeg.HWAccelNone)
	}

	// Create encode callback
	encodeSample := func(ctx context.Context, samplePath string, quality int, modifier float64) (string, error) {
		inputArgs, outputArgs := ffmpeg.BuildSampleEncodeArgs(
			vmafPreset, job.Width, job.Height,
			quality, modifier,
			true, // Force software decode for FFV1 samples
		)

		outputPath := samplePath + ".encoded.mkv"

		// Use full CPU for encoding since sample encoding is sequential
		numThreads := vmaf.GetEncodingThreads()
		threadStr := fmt.Sprintf("%d", numThreads)
		args := make([]string, 0, len(inputArgs)+len(outputArgs)+8)
		args = append(args, "-threads", threadStr, "-filter_threads", threadStr)
		args = append(args, inputArgs...)
		args = append(args, "-i", samplePath)
		args = append(args, outputArgs...)
		args = append(args, "-y", outputPath)

		cmd := exec.CommandContext(ctx, wp.cfg.FFmpegPath, args...)
		if err := cmd.Run(); err != nil {
			return "", err
		}

		return outputPath, nil
	}

	// Run analysis with threshold
	result, err := analyzer.Analyze(ctx, job.InputPath, duration, job.Height, qRange, threshold, encodeSample)
	if err != nil {
		return smartShrinkAnalysisResult{}, fmt.Errorf("VMAF analysis failed: %w", err)
	}

	if result.ShouldSkip {
		return smartShrinkAnalysisResult{ShouldSkip: true, SkipReason: result.SkipReason}, nil
	}

	return smartShrinkAnalysisResult{
		SelectedCRF:        result.OptimalCRF,
		QualityMod:         result.QualityMod,
		VMafScore:          result.VMafScore,
		BestEffort:         result.BestEffort,
		CeilingVMAF:        result.CeilingVMAF,
		EffectiveThreshold: result.EffectiveThreshold,
	}, nil
}

// quickSampleVMAF encodes one video sample at the given CRF and returns its VMAF score.
// Used by the SmartShrink retry loop to verify quality before committing to a full re-encode.
func (w *Worker) quickSampleVMAF(ctx context.Context, job *Job, preset *ffmpeg.Preset, crf int) (float64, error) {
	duration := time.Duration(job.Duration) * time.Millisecond
	positions := vmaf.SamplePositions(duration, job.InputPath, w.cfg.VMafSampleCount)
	if len(positions) == 0 {
		return 0, fmt.Errorf("no sample positions available")
	}
	singlePos := []float64{positions[len(positions)/2]}

	analysisDir, err := os.MkdirTemp(w.cfg.GetTempDir(), "smartshrink_retry_")
	if err != nil {
		return 0, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(analysisDir)

	refSamples, err := vmaf.ExtractSamples(ctx, w.cfg.FFmpegPath, job.InputPath, analysisDir, duration, singlePos)
	if err != nil {
		return 0, fmt.Errorf("extract sample: %w", err)
	}
	defer vmaf.CleanupSamples(refSamples)

	// Determine VMAF encoder: override main preset if configured
	vmafPreset := preset
	if w.cfg.VMafEncoder == "libx265" {
		vmafPreset = preset.WithEncoder(ffmpeg.HWAccelNone)
	}

	inputArgs, outputArgs := ffmpeg.BuildSampleEncodeArgs(vmafPreset, job.Width, job.Height, crf, 0, true)
	encodedPath := refSamples[0].Path + ".encoded.mkv"

	numThreads := vmaf.GetEncodingThreads()
	args := make([]string, 0, len(inputArgs)+len(outputArgs)+6)
	args = append(args, "-threads", fmt.Sprintf("%d", numThreads), "-filter_threads", fmt.Sprintf("%d", numThreads))
	args = append(args, inputArgs...)
	args = append(args, "-i", refSamples[0].Path)
	args = append(args, outputArgs...)
	args = append(args, "-y", encodedPath)

	cmd := exec.CommandContext(ctx, w.cfg.FFmpegPath, args...)
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("encode sample at CRF %d: %w", crf, err)
	}
	distSamples := []*vmaf.Sample{{Path: encodedPath}}
	defer vmaf.CleanupSamples(distSamples)

	return vmaf.ScoreSamples(ctx, w.cfg.FFmpegPath, refSamples, distSamples, job.Height)
}

// runFixedReductionAnalysis finds the CRF that achieves targetReductionPct% file-size
// reduction using sample encoding, without considering VMAF quality.
// Returns (shouldSkip, skipReason, selectedCRF, error).
func (wp *WorkerPool) runFixedReductionAnalysis(ctx context.Context, job *Job, preset *ffmpeg.Preset, targetReductionPct int) (bool, string, int, error) {
	if targetReductionPct <= 0 || targetReductionPct >= 100 {
		return true, fmt.Sprintf("invalid target_reduction_pct %d (must be 1-99)", targetReductionPct), 0, nil
	}

	duration := time.Duration(job.Duration) * time.Millisecond
	if duration < 5*time.Second {
		return true, "video too short for fixed reduction analysis", 0, nil
	}

	qRange := ffmpeg.GetQualityRange(preset.Encoder, preset.Codec)
	targetRatio := 1.0 - float64(targetReductionPct)/100.0

	tempDir := wp.cfg.GetTempDir()
	analysisDir, err := os.MkdirTemp(tempDir, "fixedred_")
	if err != nil {
		return false, "", 0, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(analysisDir)

	positions := vmaf.SamplePositions(duration, job.InputPath, wp.cfg.VMafSampleCount)
	refSamples, err := vmaf.ExtractSamples(ctx, wp.cfg.FFmpegPath, job.InputPath, analysisDir, duration, positions)
	if err != nil {
		return false, "", 0, fmt.Errorf("extract samples: %w", err)
	}
	defer vmaf.CleanupSamples(refSamples)

	var refTotalSize int64
	for _, s := range refSamples {
		if info, statErr := os.Stat(s.Path); statErr == nil {
			refTotalSize += info.Size()
		}
	}
	if refTotalSize == 0 {
		return true, "could not measure reference sample sizes", 0, nil
	}

	// Determine VMAF encoder: override main preset if configured
	vmafPreset := preset
	if wp.cfg.VMafEncoder == "libx265" {
		vmafPreset = preset.WithEncoder(ffmpeg.HWAccelNone)
	}

	encodeAndMeasure := func(crf int) (float64, error) {
		inputArgs, outputArgs := ffmpeg.BuildSampleEncodeArgs(vmafPreset, job.Width, job.Height, crf, 0, true)
		var distSize int64
		for i, ref := range refSamples {
			encodedPath := fmt.Sprintf("%s/enc_%d_%d.mkv", analysisDir, crf, i)
			numThreads := vmaf.GetEncodingThreads()
			args := []string{"-threads", fmt.Sprintf("%d", numThreads), "-filter_threads", fmt.Sprintf("%d", numThreads)}
			args = append(args, inputArgs...)
			args = append(args, "-i", ref.Path)
			args = append(args, outputArgs...)
			args = append(args, "-y", encodedPath)
			cmd := exec.CommandContext(ctx, wp.cfg.FFmpegPath, args...)
			if err := cmd.Run(); err != nil {
				return 0, fmt.Errorf("encode sample at CRF %d: %w", crf, err)
			}
			if info, statErr := os.Stat(encodedPath); statErr == nil {
				distSize += info.Size()
			}
			os.Remove(encodedPath)
		}
		return float64(distSize) / float64(refTotalSize), nil
	}

	// Binary search: find highest-quality (lowest) CRF where ratio <= targetRatio
	lo, hi := qRange.Min, qRange.Max
	bestCRF := 0
	found := false

	for lo <= hi {
		if ctx.Err() != nil {
			return false, "", 0, ctx.Err()
		}
		mid := (lo + hi) / 2
		ratio, measureErr := encodeAndMeasure(mid)
		if measureErr != nil {
			return false, "", 0, measureErr
		}
		logger.Info("Fixed reduction search", "job_id", job.ID, "crf", mid,
			"ratio", fmt.Sprintf("%.3f", ratio), "target", fmt.Sprintf("%.3f", targetRatio))
		if ratio <= targetRatio {
			bestCRF = mid
			found = true
			hi = mid - 1 // try less compression (lower CRF = better quality)
		} else {
			lo = mid + 1 // try more compression
		}
	}

	if !found {
		reason := fmt.Sprintf("fixed reduction target of %d%% is not achievable with this encoder and content", targetReductionPct)
		return true, reason, 0, nil
	}

	logger.Info("Fixed reduction analysis complete", "job_id", job.ID, "crf", bestCRF, "target_pct", targetReductionPct)
	return false, "", bestCRF, nil
}

// samePath reports whether two paths refer to the same file location after
// cleaning, case-insensitively on Windows (where paths are case-insensitive
// and this app primarily runs).
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// postEncodeFileInfo holds probe/stat metadata for one side of a post-encode
// duplicate comparison.
type postEncodeFileInfo struct {
	Path       string `json:"path"`
	Codec      string `json:"codec"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	BitrateBps int64  `json:"bitrate_bps"`
	FileSizeB  int64  `json:"filesize_bytes"`
	// DurationSec is the probed runtime in seconds; 0 if unknown.
	DurationSec float64 `json:"duration_sec,omitempty"`
}

func (f postEncodeFileInfo) toUpgradeInfo() upgrade.FileInfo {
	return upgrade.FileInfo{Codec: f.Codec, Width: f.Width, Height: f.Height, BitrateBps: f.BitrateBps, DurationSec: f.DurationSec}
}

// probePostEncodeDuplicate probes both sides of a post-encode library move conflict.
// Both probes are best-effort; failures leave codec/resolution empty.
func probePostEncodeDuplicate(ctx context.Context, prober *ffmpeg.Prober, incomingPath, existingPath string) (incoming, existing postEncodeFileInfo) {
	fill := func(path string) postEncodeFileInfo {
		fi := postEncodeFileInfo{Path: path}
		if info, err := os.Stat(path); err == nil {
			fi.FileSizeB = info.Size()
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if p, err := prober.Probe(probeCtx, path); err == nil {
			fi.Codec = p.VideoCodec
			fi.Width = p.Width
			fi.Height = p.Height
			fi.BitrateBps = p.Bitrate
			fi.DurationSec = p.Duration.Seconds()
		}
		return fi
	}
	return fill(incomingPath), fill(existingPath)
}

// buildPostEncodeDuplicateJSON marshals a DuplicateContext JSON string for a
// post-encode library move conflict review queue entry.
func buildPostEncodeDuplicateJSON(incoming, existing postEncodeFileInfo) string {
	type dupCtx struct {
		Incoming postEncodeFileInfo `json:"incoming"`
		Existing postEncodeFileInfo `json:"existing"`
	}
	b, _ := json.Marshal(dupCtx{Incoming: incoming, Existing: existing})
	return string(b)
}
