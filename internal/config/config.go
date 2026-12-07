package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"gopkg.in/yaml.v3"
)

type IntakeLibraryConfig struct {
	Movies  string `yaml:"movies"`
	TVShows string `yaml:"tv_shows"`
}

type IntakeStabilityConfig struct {
	IntervalSeconds int `yaml:"interval_seconds"`
	PassesRequired  int `yaml:"passes_required"`
}

type IntakeNamingConfig struct {
	MovieFolder string `yaml:"movie_folder"`
	MovieFile   string `yaml:"movie_file"`
	ShowFolder  string `yaml:"show_folder"`
	EpisodeFile string `yaml:"episode_file"`
}

type IntakeConfig struct {
	Enabled             bool                  `yaml:"enabled"`
	WatchFolder         string                `yaml:"watch_folder"`
	StagingFolder       string                `yaml:"staging_folder"`
	Library             IntakeLibraryConfig   `yaml:"library"`
	StabilityCheck      IntakeStabilityConfig `yaml:"stability_check"`
	ConfidenceThreshold float64               `yaml:"confidence_threshold"`
	ReviewThreshold     float64               `yaml:"review_threshold"`
	Naming              IntakeNamingConfig    `yaml:"naming"`

	// CacheTimeoutSeconds bounds the directory count-cache warm walk. On large
	// SMB shares the walk can exceed the previous fixed 30s cap; make it
	// configurable. Default 60.
	CacheTimeoutSeconds int `yaml:"cache_timeout_seconds"`

	// DuplicateResolution controls how obvious upgrades among duplicate files
	// are handled: "auto" resolves unambiguous upgrades (higher resolution,
	// HEVC over AVC at equal resolution, or a meaningfully higher bitrate at
	// equal resolution/codec) without a Review Queue entry; "manual" always
	// routes duplicates to the Review Queue. Default "auto".
	DuplicateResolution string `yaml:"duplicate_resolution"`

	// DuplicateBitrateUpgradeThreshold is the fractional bitrate increase
	// required (at equal resolution/codec) to treat the incoming file as an
	// upgrade, e.g. 0.25 means incoming must be at least 25% higher bitrate.
	DuplicateBitrateUpgradeThreshold float64 `yaml:"duplicate_bitrate_upgrade_threshold"`

	// DiscardFolder receives any file MediaForge discards on its own during
	// duplicate auto-resolution (the losing incoming file on auto-keep, the
	// replaced library file on auto-replace), so a wrong automatic call is
	// recoverable. Files a human discards from the Review Queue are not moved
	// here. Nothing is ever purged automatically. Empty means
	// "<staging_folder>/Discarded" (see EffectiveDiscardFolder).
	DiscardFolder string `yaml:"discard_folder"`

	// EnableNamingLookup controls whether files go through TMDB/TVDB/OMDb
	// identification and naming-template rename. When false, files pass
	// through to their output destination with their original filename, no
	// lookup, and no identification-failure Review Queue entries (since
	// identification never runs). Defaults to true; see Load()'s handling of
	// existing config files that predate this field.
	EnableNamingLookup bool `yaml:"enable_naming_lookup"`
}

// EffectiveDiscardFolder returns DiscardFolder, or "<StagingFolder>/Discarded"
// when unset. Returns "" if neither is configured — callers must then route
// to the Review Queue rather than delete anything.
func (c *IntakeConfig) EffectiveDiscardFolder() string {
	if c.DiscardFolder != "" {
		return c.DiscardFolder
	}
	if c.StagingFolder != "" {
		return filepath.Join(c.StagingFolder, "Discarded")
	}
	return ""
}

type APIsConfig struct {
	TMDBKey string `yaml:"tmdb_key"`
	TVDBKey string `yaml:"tvdb_key"`
	OMDbKey string `yaml:"omdb_key"`
}

type LLMConfig struct {
	Backend    string `yaml:"backend"`
	APIKey     string `yaml:"api_key"`
	Model      string `yaml:"model"`
	OllamaHost string `yaml:"ollama_host"`
}

type PosterCacheConfig struct {
	Enabled bool   `yaml:"enabled"`
	Path    string `yaml:"path"`
}

type NotificationEventsConfig struct {
	EncodeComplete  bool `yaml:"encode_complete"`
	EncodeFailed    bool `yaml:"encode_failed"`
	ReviewQueueItem bool `yaml:"review_queue_item"`
	DailySummary    bool `yaml:"daily_summary"`
	WeeklySummary   bool `yaml:"weekly_summary"`
}

type EmailNotificationConfig struct {
	Enabled         bool   `yaml:"enabled"`
	SMTPHost        string `yaml:"smtp_host"`
	SMTPPort        int    `yaml:"smtp_port"`
	SMTPTLS         bool   `yaml:"smtp_tls"`
	Username        string `yaml:"username"`
	Password        string `yaml:"password"`
	From            string `yaml:"from"`
	To              string `yaml:"to"`
	Mode            string `yaml:"mode"`             // "per_file" | "batched"
	IntervalMinutes int    `yaml:"interval_minutes"` // used when mode == "batched"
}

type NotificationsConfig struct {
	BaseURL string                   `yaml:"base_url"`
	Events  NotificationEventsConfig `yaml:"events"`
	Email   EmailNotificationConfig  `yaml:"email"`
}

type Config struct {
	// Intake is the ingest pipeline configuration
	Intake IntakeConfig `yaml:"intake"`

	// APIs holds metadata lookup service keys
	APIs APIsConfig `yaml:"apis"`

	// LLM is the optional AI verification backend config
	LLM LLMConfig `yaml:"llm"`

	// PosterCache controls artwork thumbnail caching
	PosterCache PosterCacheConfig `yaml:"poster_cache"`

	// Notifications holds all notification channel and event configuration
	Notifications NotificationsConfig `yaml:"notifications"`

	// MediaPath is the root directory to browse for media files
	MediaPath string `yaml:"media_path"`

	// TempPath is where temp files are written during transcoding.
	// If empty, defaults to os.TempDir().
	TempPath string `yaml:"temp_path"`

	// OriginalHandling determines what happens to original files after transcoding
	// Options: "replace" (rename original to .old), "keep" (keep original, new file replaces)
	OriginalHandling string `yaml:"original_handling"`

	// UseCompletedDir writes transcoded files into a "completed/" subdirectory
	// next to the source file instead of in the same directory.
	UseCompletedDir bool `yaml:"use_completed_dir"`

	// Workers is the number of concurrent transcode jobs (default 1)
	Workers int `yaml:"workers"`

	// FFmpegPath is the path to ffmpeg binary (default: "ffmpeg")
	FFmpegPath string `yaml:"ffmpeg_path"`

	// FFprobePath is the path to ffprobe binary (default: "ffprobe")
	FFprobePath string `yaml:"ffprobe_path"`

	// PushoverUserKey is the Pushover user key for notifications
	PushoverUserKey string `yaml:"pushover_user_key"`

	// PushoverAppToken is the Pushover application token for notifications
	PushoverAppToken string `yaml:"pushover_app_token"`

	// NotifyOnComplete triggers a Pushover notification when all jobs finish
	NotifyOnComplete bool `yaml:"notify_on_complete"`

	// QualityHEVC is the CRF value for HEVC encoding (lower = higher quality, default 26)
	QualityHEVC int `yaml:"quality_hevc"`

	// QualityAV1 is the CRF value for AV1 encoding (lower = higher quality, default 35)
	QualityAV1 int `yaml:"quality_av1"`

	// ScheduleEnabled enables time-based scheduling for transcoding
	ScheduleEnabled bool `yaml:"schedule_enabled"`

	// ScheduleStartHour is when transcoding is allowed to start (0-23, default 22 = 10 PM)
	ScheduleStartHour int `yaml:"schedule_start_hour"`

	// ScheduleEndHour is when transcoding must stop (0-23, default 6 = 6 AM)
	ScheduleEndHour int `yaml:"schedule_end_hour"`

	// LogLevel controls logging verbosity: debug, info, warn, error (default: info)
	LogLevel string `yaml:"log_level"`

	// KeepLargerFiles keeps transcoded files even if they're larger than the original
	// Useful for users who want codec consistency across their library
	KeepLargerFiles bool `yaml:"keep_larger_files"`

	// AllowSameCodec allows transcoding files that are already in the target codec
	// Useful for re-encoding at different bitrates or quality settings
	AllowSameCodec bool `yaml:"allow_same_codec"`

	// OutputFormat is the container format for transcoded files: "mkv", "mp4", or "preserve"
	// preserve = output matches source container
	// MKV preserves all streams; MP4 keeps audio as-is and converts text
	// subtitles to mov_text (image-based subtitles aren't supported by MP4)
	OutputFormat string `yaml:"output_format"`

	// TonemapHDR enables automatic HDR to SDR conversion (default: false)
	// When enabled, HDR content (HDR10, HLG) is tonemapped to SDR using CPU.
	// When disabled, HDR metadata is preserved for HDR-capable displays.
	TonemapHDR bool `yaml:"tonemap_hdr"`

	// TonemapAlgorithm is the tonemapping algorithm to use: "hable", "bt2390", "reinhard"
	// Default is "hable" (filmic, good for movies)
	TonemapAlgorithm string `yaml:"tonemap_algorithm"`

	// MaxConcurrentAnalyses limits how many SmartShrink VMAF analyses can run simultaneously.
	// VMAF analysis is CPU-intensive and cannot be hardware accelerated.
	// Default is 1 to avoid high CPU usage on media servers.
	// Range: 1-3
	MaxConcurrentAnalyses int `yaml:"max_concurrent_analyses"`

	// EncoderSpeed is the transcoding speed preset: "slowest", "slower", "slow", "medium", "fast"
	EncoderSpeed string `yaml:"encoder_speed"`

	// TranscodeMode selects encoding strategy: "smartshrink" (default) or "fixed_reduction"
	TranscodeMode string `yaml:"transcode_mode"`

	// TargetReductionPct is the target file-size reduction for fixed_reduction mode (1-99).
	// 40 means output should be ~60% of the original size.
	TargetReductionPct int `yaml:"target_reduction_pct"`

	// DefaultPreset is the encode preset used for AVC files from the intake pipeline.
	// Defaults to "smartshrink-hevc".
	DefaultPreset string `yaml:"default_preset"`

	// DefaultQuality is the SmartShrink quality tier for intake-queued AVC files.
	// Options: "excellent", "good", "acceptable"
	DefaultQuality string `yaml:"default_quality"`

	// SkipSmartShrinkForAV1 sends AV1-sourced files straight to the Review Queue
	// instead of running SmartShrink analysis/encode on them. AV1 already
	// compresses better than HEVC/AVC at comparable quality, so a SmartShrink
	// re-encode of an AV1 source usually can't beat the original size and just
	// burns VMAF-analysis time before landing in Review Queue anyway. Leave this
	// disabled if you intentionally want AV1 sources re-encoded to HEVC/AVC for
	// decoder-compatibility reasons (e.g. a device or platform that can't
	// decode AV1). Default: false (SmartShrink still attempts AV1 sources).
	SkipSmartShrinkForAV1 bool `yaml:"skip_smartshrink_for_av1"`

	// SmartShrinkAdaptiveTarget makes SmartShrink probe the source content's
	// real achievable VMAF ceiling before searching, and targets
	// min(tier_threshold, ceiling) instead of always chasing the tier's
	// fixed absolute threshold. Prevents wasted search time and oversized
	// outputs on content whose quality ceiling sits below the configured
	// tier. Default: true. Validated against ~45 real jobs across multiple
	// shows and both tier ranges before being made the default.
	SmartShrinkAdaptiveTarget bool `yaml:"smartshrink_adaptive_target"`

	// VMafSampleCount is how many short clips SmartShrink extracts from the
	// source to estimate VMAF (both for the tier search and, when
	// SmartShrinkAdaptiveTarget is enabled, the ceiling probe). More samples
	// reduce sensitivity to any single atypical clip (e.g. a recap card or
	// black frame) skewing the average. Range: 3-6.
	VMafSampleCount int `yaml:"vmaf_sample_count"`

	// VMafEncoder specifies which encoder to use for VMAF sample encoding.
	// Options: "auto" (use main encoder), "libx265" (CPU software encoder).
	// Default: "auto" (existing behavior).
	// Set to "libx265" if your main encoder (e.g., Quick Sync) has reliability
	// issues with VMAF sample encoding. VMAF analysis is I/O-bound; using CPU
	// for samples while keeping hardware encoding for main output is a good
	// tradeoff for reliability.
	VMafEncoder string `yaml:"vmaf_encoder"`
}

// defaultPosterCachePath returns a platform-appropriate poster cache directory.
func defaultPosterCachePath() string {
	if runtime.GOOS == "windows" {
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = `C:\ProgramData`
		}
		return filepath.Join(appData, "mediaforge", "poster_cache")
	}
	return "/config/poster_cache"
}

// DefaultConfig returns a config with sensible defaults
func DefaultConfig() *Config {
	return &Config{
		Intake: IntakeConfig{
			Enabled:       false,
			WatchFolder:   "/incoming",
			StagingFolder: "/staging",
			Library: IntakeLibraryConfig{
				Movies:  "/media/Movies",
				TVShows: "/media/TV Shows",
			},
			StabilityCheck: IntakeStabilityConfig{
				IntervalSeconds: 10,
				PassesRequired:  6,
			},
			ConfidenceThreshold:              0.85,
			ReviewThreshold:                  0.60,
			CacheTimeoutSeconds:              60,
			DuplicateResolution:              "auto",
			DuplicateBitrateUpgradeThreshold: 0.25,
			EnableNamingLookup:               true,
			Naming: IntakeNamingConfig{
				MovieFolder: "{title} ({year})",
				MovieFile:   "{title} ({year})",
				ShowFolder:  "{show} ({year})",
				EpisodeFile: "{show} - S{season:02d}E{episode:02d} - {episode_title}",
			},
		},
		LLM: LLMConfig{
			OllamaHost: "http://localhost:11434",
		},
		PosterCache: PosterCacheConfig{
			Enabled: true,
			Path:    defaultPosterCachePath(),
		},
		MediaPath:                 "/media",
		TempPath:                  "", // defaults to os.TempDir()
		OriginalHandling:          "replace",
		Workers:                   1,
		FFmpegPath:                "ffmpeg",
		FFprobePath:               "ffprobe",
		QualityHEVC:               0, // 0 = use encoder-specific default
		QualityAV1:                0, // 0 = use encoder-specific default
		ScheduleEnabled:           false,
		ScheduleStartHour:         22, // 10 PM
		ScheduleEndHour:           6,  // 6 AM
		LogLevel:                  "info",
		OutputFormat:              "preserve",
		TonemapHDR:                false,
		TonemapAlgorithm:          "hable",
		MaxConcurrentAnalyses:     1,
		EncoderSpeed:              "medium",
		TranscodeMode:             "smartshrink",
		TargetReductionPct:        40,
		DefaultPreset:             "smartshrink-hevc",
		DefaultQuality:            "good",
		SkipSmartShrinkForAV1:     false,
		SmartShrinkAdaptiveTarget: true,
		VMafSampleCount:           4,
		VMafEncoder:               "auto",
		Notifications: NotificationsConfig{
			Events: NotificationEventsConfig{
				EncodeComplete:  false,
				EncodeFailed:    true,
				ReviewQueueItem: true,
				DailySummary:    false,
				WeeklySummary:   false,
			},
			Email: EmailNotificationConfig{
				SMTPPort:        587,
				SMTPTLS:         true,
				Mode:            "per_file",
				IntervalMinutes: 60,
			},
		},
	}
}

// Load reads config from a YAML file, applying defaults for missing values
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// No config file - create one with defaults
			if saveErr := cfg.Save(path); saveErr != nil {
				fmt.Printf("Warning: Could not create config file: %v\n", saveErr)
			}
			return cfg, nil
		}
		return nil, err
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}

	// Apply defaults for empty values
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = "ffmpeg"
	}
	if cfg.FFprobePath == "" {
		cfg.FFprobePath = "ffprobe"
	}

	// Normalize tool paths so forward slashes and redundant separators work on
	// all platforms. filepath.Clean("ffmpeg") == "ffmpeg" (no-op for bare names).
	cfg.FFmpegPath = filepath.Clean(cfg.FFmpegPath)
	cfg.FFprobePath = filepath.Clean(cfg.FFprobePath)

	if cfg.Workers < 1 {
		cfg.Workers = 1
	}

	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	if cfg.OutputFormat == "" {
		cfg.OutputFormat = "preserve"
	}

	if cfg.EncoderSpeed == "" {
		cfg.EncoderSpeed = "medium"
	}
	if cfg.TranscodeMode == "" {
		cfg.TranscodeMode = "smartshrink"
	}
	if cfg.TargetReductionPct == 0 {
		cfg.TargetReductionPct = 40
	}

	// Validate tonemapping algorithm (use shared validation)
	cfg.TonemapAlgorithm = ValidateTonemapAlgorithm(cfg.TonemapAlgorithm)

	// Validate max concurrent analyses (1-3)
	if cfg.MaxConcurrentAnalyses < 1 {
		cfg.MaxConcurrentAnalyses = 1
	}
	if cfg.MaxConcurrentAnalyses > 3 {
		cfg.MaxConcurrentAnalyses = 3
	}

	if cfg.DefaultPreset == "" {
		cfg.DefaultPreset = "smartshrink-hevc"
	}
	if cfg.DefaultQuality == "" {
		cfg.DefaultQuality = "good"
	}

	// Validate VMAF sample count (3-6)
	if cfg.VMafSampleCount < 3 {
		cfg.VMafSampleCount = 4
	}
	if cfg.VMafSampleCount > 6 {
		cfg.VMafSampleCount = 6
	}

	// Intake defaults
	if cfg.Intake.StabilityCheck.IntervalSeconds < 1 {
		cfg.Intake.StabilityCheck.IntervalSeconds = 10
	}
	if cfg.Intake.StabilityCheck.PassesRequired < 1 {
		cfg.Intake.StabilityCheck.PassesRequired = 6
	}
	if cfg.Intake.ConfidenceThreshold == 0 {
		cfg.Intake.ConfidenceThreshold = 0.85
	}
	if cfg.Intake.ReviewThreshold == 0 {
		cfg.Intake.ReviewThreshold = 0.60
	}
	if cfg.Intake.CacheTimeoutSeconds < 1 {
		cfg.Intake.CacheTimeoutSeconds = 60
	}
	if cfg.Intake.DuplicateResolution != "manual" {
		cfg.Intake.DuplicateResolution = "auto"
	}
	if cfg.Intake.DuplicateBitrateUpgradeThreshold <= 0 {
		cfg.Intake.DuplicateBitrateUpgradeThreshold = 0.25
	}
	if cfg.Intake.Naming.MovieFolder == "" {
		cfg.Intake.Naming.MovieFolder = "{title} ({year})"
	}
	if cfg.Intake.Naming.MovieFile == "" {
		cfg.Intake.Naming.MovieFile = "{title} ({year})"
	}
	if cfg.Intake.Naming.ShowFolder == "" {
		cfg.Intake.Naming.ShowFolder = "{show} ({year})"
	}
	if cfg.Intake.Naming.EpisodeFile == "" {
		cfg.Intake.Naming.EpisodeFile = "{show} - S{season:02d}E{episode:02d} - {episode_title}"
	}

	// EnableNamingLookup defaults to true. A plain yaml.Unmarshal can't tell
	// "key absent" from "explicitly false" for a bool, so existing config
	// files that predate this field (which would otherwise unmarshal it as
	// false and silently disable identification) are detected via a raw
	// parse and backfilled to true.
	var rawCfg map[string]interface{}
	if yaml.Unmarshal(data, &rawCfg) == nil {
		intakeRaw, _ := rawCfg["intake"].(map[string]interface{})
		if _, present := intakeRaw["enable_naming_lookup"]; !present {
			cfg.Intake.EnableNamingLookup = true
		}
	} else {
		cfg.Intake.EnableNamingLookup = true
	}
	if cfg.LLM.OllamaHost == "" {
		cfg.LLM.OllamaHost = "http://localhost:11434"
	}

	// Notification defaults
	if cfg.Notifications.Email.SMTPPort == 0 {
		cfg.Notifications.Email.SMTPPort = 587
	}
	if cfg.Notifications.Email.Mode == "" {
		cfg.Notifications.Email.Mode = "per_file"
	}
	if cfg.Notifications.Email.IntervalMinutes < 1 {
		cfg.Notifications.Email.IntervalMinutes = 60
	}

	return cfg, nil
}

// Save writes the config to a YAML file
func (c *Config) Save(path string) error {
	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0644)
}

// GetTempDir returns the directory for temp files.
// If TempPath is set, returns that; otherwise defaults to os.TempDir()
// to avoid writing temp files to slow or unreliable media filesystems (#103).
func (c *Config) GetTempDir() string {
	if c.TempPath != "" {
		return c.TempPath
	}
	return os.TempDir()
}

// ResolveConfigPath returns the effective config file path.
// If explicit is non-empty (user flag or CONFIG_PATH env var), it is returned
// unchanged. On Windows, always resolves to %APPDATA%\MediaForge\mediaforge.yaml
// so the process finds its config regardless of working directory (e.g. when
// launched as a Windows service); Load() creates the file there if missing.
func ResolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "MediaForge", "mediaforge.yaml")
		}
	}
	return "config/mediaforge.yaml"
}

// EnsureWindowsDirs creates %APPDATA%\MediaForge and a logs subdirectory on
// Windows. On non-Windows systems this is a no-op. Returns the MediaForge
// AppData base directory (used for log/DB path derivation), or "" if not
// applicable.
func EnsureWindowsDirs() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return ""
	}
	base := filepath.Join(appData, "MediaForge")
	for _, dir := range []string{base, filepath.Join(base, "logs")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "mediaforge: could not create %s: %v\n", dir, err)
		}
	}
	return base
}
