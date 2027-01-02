package tui

import (
	"github.com/SurgeDM/Surge/internal/orchestrator"
	engineprogress "github.com/SurgeDM/Surge/internal/progress"
	"github.com/SurgeDM/Surge/internal/transferui"

	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/SurgeDM/Surge/internal/config"
	"github.com/SurgeDM/Surge/internal/power"
	downloadservice "github.com/SurgeDM/Surge/internal/service"
	"github.com/SurgeDM/Surge/internal/tui/colors"
	"github.com/SurgeDM/Surge/internal/tui/components"
	"github.com/SurgeDM/Surge/internal/types"
	"github.com/SurgeDM/Surge/internal/version"
)

// InitializeTUI prepares global TUI state like styles and component caches.
// This should be called exactly once before any TUI elements are rendered.
func InitializeTUI() {
	InitializeStyles()
	components.InitializeStatusCache()
}

// IsTestMode is set by tests to avoid blocking calls to terminal interrogation
var IsTestMode bool

type UIState int // Defines UIState as int to be used in rootModel

const (
	DashboardState UIState = iota
	InputState
	DetailState
	FilePickerState
	DuplicateWarningState
	SearchState
	SettingsState
	ExtensionConfirmationState
	BatchFilePickerState
	BatchConfirmState
	UpdateAvailableState
	URLUpdateState
	QuitConfirmState
	RestartConfirmState
	HelpModalState
	BugReportTargetState
	BugReportSystemDetailsState
	BugReportLogPathState
	SpeedLimitsState
	CategoryPickerState
	CategoryMoveConfirmState
	PurgeConfirmState
	RemoveConfirmState
	SettingsConfirmState
	LogMessageState
)

type FilePickerOrigin int

const (
	FilePickerOriginNone FilePickerOrigin = iota
	FilePickerOriginAdd
	FilePickerOriginSettings
	FilePickerOriginExtension
	FilePickerOriginTheme
	FilePickerOriginCategory
)

const (
	TabQueued         = 0
	TabActive         = 1
	TabDone           = 2
	TabAll            = 3
	dashboardTabCount = 4
)

type DownloadModel struct {
	lastMapRanges    []types.Task
	writingRanges    []types.Task
	lastMapWrite     time.Time
	liveProgress     bool // state belongs to the local engine; never overwrite it with event snapshots.
	processing       bool
	processed        bool
	hookError        string
	moving           bool
	fileMissing      bool
	ID               string
	URL              string
	Filename         string
	FilenameLower    string
	Destination      string  // Full path to the destination file
	categoryOverride *string // Explicit dashboard category; empty means Uncategorized.
	Total            int64
	Downloaded       int64
	Speed            float64
	Connections      int
	RateLimit        int64 // Speed limit in bytes/sec
	RateLimitSet     bool  // Whether RateLimit is an explicit per-download override

	StartTime   time.Time
	Elapsed     time.Duration
	etaSpeed    float64       // Heavily smoothed speed strictly for stable ETA calculation
	hasEtaSpeed bool          // True if etaSpeed has been seeded
	lastETA     time.Duration // Last computed ETA for UI stability

	progress progress.Model

	// Unified architecture: View Model updated by events
	// No direct state access or polling reporter
	state *engineprogress.DownloadProgress // Keep for now if needed for details view, but mostly passive

	phase         string
	receivedBytes bool
	done          bool
	started       bool // Engine has confirmed start
	err           error
	paused        bool
	pausing       bool // UI state: transitioning to pause
	resuming      bool // UI state: waiting for async resume
	rateLimited   bool
}

type RootModel struct {
	lifecycleRevision uint64
	resyncing         bool
	resyncGeneration  uint64
	resyncRetryDelay  time.Duration
	downloads         []*DownloadModel
	width             int
	height            int
	state             UIState
	activeTab         int // TabQueued, TabActive, TabDone, or TabAll
	pinnedTab         int // -1=None, otherwise a dashboard tab
	inputs            []textinput.Model
	focusedInput      int
	hideMirrors       bool
	purgeTargetID     string
	removeTargetID    string
	pendingRemovals   map[string]bool
	// Service Interface
	// Core
	Service      downloadservice.DownloadService
	Orchestrator *orchestrator.LifecycleManager

	// File picker for directory selection
	filepicker             filepicker.Model
	filepickerOriginalPath string
	filepickerOrigin       FilePickerOrigin

	// Bubbles help component
	help help.Model

	// Bubbles list component for download listing
	list list.Model

	PWD string

	// Duplicate detection
	pendingDownloadID           string // Requested ID pending confirmation
	pendingURL                  string // URL pending confirmation
	pendingPath                 string // Path pending confirmation
	pendingIsDefaultPath        bool
	pendingFilename             string   // Filename pending confirmation
	pendingMirrors              []string // Mirrors pending confirmation
	pendingHeaders              map[string]string
	pendingWorkers              int    // Per-task worker override pending confirmation
	pendingMinChunkSize         int64  // Per-task min chunk size override pending confirmation
	pendingSkipDuplicateWarning bool   // Request-specific duplicate warning override
	duplicateInfo               string // Info about the duplicate

	// Graph Data
	SpeedHistory           []float64 // Stores the last ~60 ticks of speed data
	lastSpeedHistoryUpdate time.Time // Last time SpeedHistory was updated (for 0.5s sampling)
	cachedTotalSpeed       int64     // Cached total speed (bytes/s), updated once per progress batch
	graphRenderer          *GraphRenderer
	// Dashboard render caches are pointers because View() has a value receiver:
	// an inline value would be copied and the write discarded every frame.
	chunkMapCache    *renderCache[chunkMapRenderKey]
	graphBoxCache    *graphBoxCache
	headerBoxCache   *renderCache[headerBoxRenderKey]
	logBoxCache      *renderCache[logBoxRenderKey]
	listBoxCache     *listBoxCache
	detailsPaneCache *renderCache[detailsPaneRenderKey]
	logRenderVersion uint64
	lastResizeTime   time.Time

	// Notification log system
	logViewport        viewport.Model // Scrollable log viewport
	logEntries         []string       // Log entries for download events
	logKinds           []logKind      // Semantic styles, applied using the current palette
	logFocused         bool           // Whether the log viewport is focused
	logCursor          int
	logMessage         string
	logMessageViewport viewport.Model

	// Settings
	Settings *config.Settings // Application settings
	// SaveSettingsFunc owns persistence for this model. Local TUIs write the
	// user config; remote TUIs replace this with a daemon-backed implementation.
	// A nil function makes settings read-only and must never write defaults.
	SaveSettingsFunc      func(*config.Settings) error
	SettingsReadOnly      bool
	SettingsBaseline      *config.Settings // Snapshot of settings when entering the settings view
	StartupConfigWarnings []string         // Config validation warnings to emit on first render
	SettingsActiveTab     int              // Active category tab
	SettingsSelectedRow   int              // Selected setting within current tab
	settingsDetailScroll  int
	SettingsFocusedPane   int             // Focused settings pane (0 = Tabs, 1 = List)
	SettingsIsEditing     bool            // Whether currently editing a value
	SettingsInput         textinput.Model // Input for editing string/int values
	settingsError         string          // Current validation error in settings
	settingsAction        *settingsAction
	ExtensionTokenCopied  bool // Flash message for "Token Copied!"

	// Speed Limits Modal
	speedLimitsCursor    int
	speedLimitsIsEditing bool
	speedLimitsError     string

	// Selection persistence
	SelectedDownloadID string // ID of the currently selected download
	ManualTabSwitch    bool   // Whether the last tab switch was manual

	// Search functionality
	searchInput  textinput.Model // Text input for search
	searchActive bool            // Whether search mode is active
	searchQuery  string          // Current search query

	helpSearchInput  textinput.Model
	helpSearchActive bool
	helpSearchQuery  string

	settingsSearchInput  textinput.Model
	settingsSearchActive bool
	settingsSearchQuery  string

	// Batch import
	pendingBatchURLs         []string // URLs pending batch import
	pendingBatchRequests     []types.DownloadEvent
	pendingRequestQueue      []types.DownloadEvent
	pendingBatchRequestQueue []types.DownloadEvent
	batchFilePath            string // Path to the batch file

	// URL Refresh
	urlUpdateInput textinput.Model // Text input for updating URL

	// Category manager
	categoryFilter       string // Dashboard filter ("" = all)
	categoryPickerCursor int
	categoryPickerAssign bool
	categoryPickerTarget string
	pendingCategory      string
	AssignCategoryFunc   func(string, string, bool) error
	catMgrEditField      int                // 0=Name, 1=Description, 2=Pattern, 3=Path
	catMgrInputs         [5]textinput.Model // Inputs for Name, Description, Pattern, Path, command
	catMgrIsNew          bool               // Whether adding a new category
	// Quit confirm button focus (0 = Yep!, 1 = Nope)
	quitConfirmFocused int

	// Bug report flow context
	bugReportIncludeSystemInfo bool
	bugReportIncludeLatestLog  bool

	// Keybindings
	keys                *config.KeyMap
	lastKeyMapModTime   time.Time
	lastConfigCheckTime time.Time

	// Server port for display
	ServerPort int
	ServerHost string
	IsRemote   bool

	// Update check
	UpdateInfo     *version.UpdateInfo // Update information (nil if no update available)
	CurrentVersion string              // Current version of Surge
	CurrentCommit  string              // Current commit hash of Surge

	InitialDarkBackground bool // Captured at startup for "System" theme

	logoCache string // Cached logo with gradient applied

	enqueueCtx       context.Context
	cancelEnqueue    context.CancelFunc
	shuttingDown     bool
	RestartRequested bool   // Flag to signal process re-exec after TUI shutdown
	WindowsSetupPath string // Verified installer to launch after TUI shutdown

	autoShutdownArmed     bool
	autoShutdownTriggered bool
	autoShutdownRetrying  bool
	powerController       power.Controller
	powerInhibitorRelease power.ReleaseFunc

	ToggleServiceFunc func(bool) error

	spinner spinner.Model
}

// NewDownloadModel creates a new download model
func NewDownloadModel(id string, url string, filename string, total int64) *DownloadModel {
	// Create dummy state container for compatibility if needed
	state := engineprogress.New(id, total)
	p := progress.New(progress.WithSpringOptions(0.5, 0.1))
	applyProgressTheme(&p)
	return &DownloadModel{
		ID:            id,
		URL:           url,
		Filename:      filename,
		FilenameLower: strings.ToLower(filename),
		Total:         total,
		StartTime:     time.Now(),
		progress:      p,
		state:         state,
	}
}

// UpdateETA calculates the remaining time and applies EMA smoothing to prevent jitter.
// This should be called once per progress update, NOT per render frame.
func (d *DownloadModel) UpdateETA() {
	if d.Total <= 0 || d.Speed <= 0 || !transferui.FiniteRate(d.Speed) {
		d.lastETA = 0
		return
	}

	if !d.hasEtaSpeed {
		d.etaSpeed = d.Speed
		d.hasEtaSpeed = true
	} else {
		const etaAlpha = 0.02
		d.etaSpeed = etaAlpha*d.Speed + (1-etaAlpha)*d.etaSpeed
	}

	eta, known := transferui.ETA(d.Total, d.Downloaded, d.etaSpeed)
	if !known {
		d.lastETA = 0
		return
	}
	d.lastETA = eta
}

func InitialRootModel(serverPort int, currentVersion string, service downloadservice.DownloadService, orchestrator *orchestrator.LifecycleManager, settings *config.Settings, noResume bool, currentCommit ...string) RootModel {
	var statuses []types.DownloadStatus
	if service != nil {
		statuses, _ = service.List()
	}
	return initialRootModel(serverPort, currentVersion, service, orchestrator, settings, noResume, statuses, currentCommit...)
}

// InitialRootModelWithStatuses builds a model from statuses already fetched by
// the caller. It avoids a second network request during remote TUI startup.
func InitialRootModelWithStatuses(serverPort int, currentVersion string, service downloadservice.DownloadService, orchestrator *orchestrator.LifecycleManager, settings *config.Settings, noResume bool, statuses []types.DownloadStatus, currentCommit ...string) RootModel {
	return initialRootModel(serverPort, currentVersion, service, orchestrator, settings, noResume, statuses, currentCommit...)
}

func initialRootModel(serverPort int, currentVersion string, service downloadservice.DownloadService, orchestrator *orchestrator.LifecycleManager, settings *config.Settings, noResume bool, statuses []types.DownloadStatus, currentCommit ...string) RootModel {
	initialDarkBackground := true
	if !IsTestMode {
		initialDarkBackground = lipgloss.HasDarkBackground(os.Stdin, os.Stdout)
	}
	commitValue := "unknown"
	if len(currentCommit) > 0 {
		if trimmed := strings.TrimSpace(currentCommit[0]); trimmed != "" {
			commitValue = trimmed
		}
	}

	if settings == nil {
		settings = config.DefaultSettings()
	} else {
		settings = settings.Clone()
	}

	urlInput := textinput.New()
	urlInput.Placeholder = "https://example.com/file.zip"
	urlInput.Focus()
	urlInput.SetWidth(InputWidth)
	urlInput.Prompt = ""

	pathInput := textinput.New()
	pathInput.Placeholder = "."
	pathInput.SetWidth(InputWidth)
	pathInput.Prompt = ""
	pathInput.SetValue(".")

	filenameInput := textinput.New()
	filenameInput.Placeholder = "(auto-detect)"
	filenameInput.SetWidth(InputWidth)
	filenameInput.Prompt = ""

	mirrorsInput := textinput.New()
	mirrorsInput.Placeholder = "http://mirror1.com, http://mirror2.com"
	mirrorsInput.SetWidth(InputWidth)
	mirrorsInput.Prompt = ""

	pwd, _ := os.Getwd()

	homeDir, _ := os.UserHomeDir()
	downloadsDir := filepath.Join(homeDir, "Downloads")
	fp := filepicker.New()
	fp.CurrentDirectory = downloadsDir
	fp.DirAllowed = true
	fp.FileAllowed = false
	fp.ShowHidden = false
	fp.ShowSize = true
	fp.ShowPermissions = true
	fp.SetHeight(FilePickerHeight)
	applyFilepickerTheme(&fp)

	keys, errKeys := config.LoadKeyMap()
	if keys == nil {
		keys = config.DefaultKeyMap()
	}
	if errKeys != nil {
		keys.StartupWarnings = append(keys.StartupWarnings, fmt.Sprintf("Failed to load keymap: %v", errKeys))
	}

	var keyMapModTime time.Time
	if info, err := os.Stat(config.GetKeyMapConfigPath()); err == nil {
		keyMapModTime = info.ModTime()
	}

	// Capture any config warnings produced during load so Init() can surface
	// them in the activity log once the viewport is ready.
	var startupConfigWarnings []string
	if len(settings.StartupWarnings) > 0 {
		startupConfigWarnings = append(startupConfigWarnings, settings.StartupWarnings...)
	}
	if len(keys.StartupWarnings) > 0 {
		startupConfigWarnings = append(startupConfigWarnings, keys.StartupWarnings...)
	}

	// Override AutoResume if CLI flag provided
	if noResume {
		settings.General.AutoResume.Value = false
	}

	applyColorModeForTheme(config.Resolve[int](settings.General.Theme), config.Resolve[string](settings.General.ThemePath), initialDarkBackground)

	downloads := make([]*DownloadModel, 0, len(statuses))
	for _, status := range statuses {
		downloads = append(downloads, downloadModelFromStatus(status, config.Resolve[bool](settings.General.AutoResume)))
	}

	// Initialize the download list
	downloadList := NewDownloadList(80, 20) // Default size, will be resized on WindowSizeMsg

	// Initialize help
	helpModel := help.New()
	helpModel.Styles.ShortKey = lipgloss.NewStyle().Foreground(colors.LightGray())
	helpModel.Styles.ShortDesc = lipgloss.NewStyle().Foreground(colors.Gray())
	helpModel.Styles.FullKey = lipgloss.NewStyle().Foreground(colors.Pink())
	helpModel.Styles.FullDesc = lipgloss.NewStyle().Foreground(colors.LightGray())

	// Initialize settings input for editing
	settingsInput := textinput.New()
	settingsInput.SetWidth(40)
	settingsInput.Prompt = ""

	// Initialize search input
	searchInput := textinput.New()
	searchInput.Placeholder = "Type to search..."
	searchInput.SetWidth(30)
	searchInput.Prompt = ""

	// Initialize URL update input
	urlUpdateInput := textinput.New()
	urlUpdateInput.Placeholder = "https://example.com/newlink.zip"
	urlUpdateInput.SetWidth(InputWidth)
	urlUpdateInput.Prompt = ""

	// Initialize Category Manager inputs
	catNameInput := textinput.New()
	catNameInput.Placeholder = "Videos"
	catNameInput.SetWidth(30)
	catNameInput.Prompt = ""

	catDescInput := textinput.New()
	catDescInput.Placeholder = "Video files (.mp4, .mkv)"
	catDescInput.SetWidth(50)
	catDescInput.Prompt = ""

	catPatternInput := textinput.New()
	catPatternInput.Placeholder = "Blank for manual only"
	catPatternInput.SetWidth(50)
	catPatternInput.Prompt = ""

	catPathInput := textinput.New()
	catPathInput.Placeholder = "/home/user/Videos"
	catPathInput.SetWidth(50)
	catPathInput.Prompt = ""

	catCommandInput := textinput.New()
	catCommandInput.Placeholder = `hatchzip x "$f" -y`
	catCommandInput.Prompt = ""

	enqueueCtx, cancelEnqueue := context.WithCancel(context.Background())

	// A single root-level spinner provides a shared animation frame for rendering,
	// avoiding the CPU and redraw overhead of independent per-item spinners on
	// large download lists.
	s := spinner.New()
	// Use frames present in the recommended font without Braille fallback.
	s.Spinner = spinner.Line

	m := RootModel{
		downloads:             downloads,
		activeTab:             TabAll,
		pinnedTab:             -1,
		inputs:                []textinput.Model{urlInput, mirrorsInput, pathInput, filenameInput},
		state:                 DashboardState,
		filepicker:            fp,
		help:                  helpModel,
		list:                  downloadList,
		Service:               service,
		Orchestrator:          orchestrator,
		PWD:                   pwd,
		Settings:              settings,
		SaveSettingsFunc:      config.SaveSettings,
		StartupConfigWarnings: startupConfigWarnings,
		SettingsActiveTab:     0,
		SettingsSelectedRow:   0,
		SettingsFocusedPane:   1,
		SpeedHistory:          make([]float64, GraphHistoryPoints), // 60 points of history (60s at 1s interval)
		graphRenderer:         NewGraphRenderer(),
		chunkMapCache:         &renderCache[chunkMapRenderKey]{},
		graphBoxCache:         &graphBoxCache{},
		headerBoxCache:        &renderCache[headerBoxRenderKey]{},
		logBoxCache:           &renderCache[logBoxRenderKey]{},
		listBoxCache:          &listBoxCache{},
		detailsPaneCache:      &renderCache[detailsPaneRenderKey]{},
		logViewport:           viewport.New(viewport.WithWidth(40), viewport.WithHeight(5)), // Default size, will be resized
		logEntries:            make([]string, 0),
		SettingsInput:         settingsInput,
		searchInput:           searchInput,
		helpSearchInput:       textinput.New(),
		settingsSearchInput:   textinput.New(),
		urlUpdateInput:        urlUpdateInput,
		catMgrInputs:          [5]textinput.Model{catNameInput, catDescInput, catPatternInput, catPathInput, catCommandInput},
		keys:                  keys,
		lastKeyMapModTime:     keyMapModTime,
		lastConfigCheckTime:   time.Now(),
		ServerPort:            serverPort,
		CurrentVersion:        currentVersion,
		CurrentCommit:         commitValue,
		InitialDarkBackground: initialDarkBackground,
		enqueueCtx:            enqueueCtx,
		cancelEnqueue:         cancelEnqueue,
		powerController:       power.NewController(),
		spinner:               s,
	}

	if store, ok := service.(downloadservice.SettingsService); ok {
		m.SaveSettingsFunc = store.UpdateSettings
	}

	InitAuthToken() // Cache auth token for TUI to avoid per-frame disk I/O

	m.refreshThemeCaches()
	m.cachedTotalSpeed = m.calcTotalSpeedBps()

	return m
}

// WithEnqueueContext lets callers bind model-initiated probes to a process-level
// shutdown context instead of the model's default standalone context.
func (m RootModel) WithEnqueueContext(ctx context.Context, cancel context.CancelFunc) RootModel {
	if ctx == nil {
		ctx = context.Background()
	}
	if cancel == nil {
		cancel = func() {}
	}
	m.enqueueCtx = ctx
	m.cancelEnqueue = cancel
	return m
}

type ViewStats struct {
	ActiveCount     int
	QueuedCount     int
	DownloadedCount int
	TotalDownloaded int64
}

func (m RootModel) Init() tea.Cmd {
	var cmds []tea.Cmd

	cmds = append(cmds, m.spinner.Tick)

	// Trigger update check if not disabled in settings
	if !config.Resolve[bool](m.Settings.General.SkipUpdateCheck) {
		cmds = append(cmds, checkForUpdateCmd(m.CurrentVersion))
	}

	// Async resume of downloads
	var resumeIDs []string
	for _, d := range m.downloads {
		if d.resuming {
			resumeIDs = append(resumeIDs, d.ID)
		}
	}

	if len(resumeIDs) > 0 && m.Service != nil {
		cmds = append(cmds, func() tea.Msg {
			errs := m.Service.ResumeBatch(resumeIDs)

			// Dispatch individual messages for UI updates
			batch := make([]tea.Cmd, 0, len(resumeIDs))
			for i, id := range resumeIDs {
				err := errs[i]
				// Capture for closure
				currentID := id
				currentErr := err
				batch = append(batch, func() tea.Msg {
					return resumeResultMsg{id: currentID, err: currentErr}
				})
			}
			return tea.Batch(batch...)()
		})
	}

	// Emit any config warnings from startup into the activity log
	if len(m.StartupConfigWarnings) > 0 {
		warnings := m.StartupConfigWarnings
		cmds = append(cmds, func() tea.Msg {
			return startupConfigWarningMsg(warnings)
		})
	}

	if m.isAutoShutdownEnabled() {
		cmds = append(cmds, func() tea.Msg {
			return autoShutdownCheckMsg{}
		})
	}

	return tea.Batch(cmds...)
}

// FindDownloadByID finds a download by its ID
func (m *RootModel) FindDownloadByID(id string) *DownloadModel {
	for _, d := range m.downloads {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// Helper to get downloads for the current tab
func (m RootModel) getFilteredDownloads() []*DownloadModel {
	var filtered []*DownloadModel
	searchLower := strings.ToLower(m.searchQuery)

	for _, d := range m.downloads {
		// Apply tab filter first
		switch m.activeTab {
		case TabAll:
			// All states remain subject to the search and category filters below.
		case TabQueued:
			// Queued includes paused downloads and anything not currently active or done
			if d.done || (!d.paused && !d.pausing && (d.Speed > 0 || d.Connections > 0 || d.started)) {
				continue
			}
		case TabActive:
			// Active excludes paused downloads and anything without current activity
			if d.done || d.paused || d.pausing || (d.Speed == 0 && d.Connections == 0 && !d.started) {
				continue
			}
		case TabDone:
			if !d.done {
				continue
			}
		}

		// Apply dashboard category filter.
		if m.categoryFilter != "" && m.Settings != nil && config.Resolve[bool](m.Settings.Categories.CategoryEnabled) {
			if !m.matchesCategoryFilter(d) {
				continue
			}
		}

		// Apply search filter if query is set
		if m.searchQuery != "" {
			if !strings.Contains(d.FilenameLower, searchLower) {
				continue
			}
		}

		filtered = append(filtered, d)
	}
	return filtered
}

func (m RootModel) matchesCategoryFilter(d *DownloadModel) bool {
	filter := m.categoryFilter
	if filter == "" {
		return true
	}

	if d.categoryOverride != nil {
		if filter == "Uncategorized" {
			return *d.categoryOverride == ""
		}
		return *d.categoryOverride == filter
	}

	filename := strings.TrimSpace(d.Filename)
	if filename == "" || filename == "Queued" {
		if d.Destination != "" {
			if destBase := strings.TrimSpace(filepath.Base(d.Destination)); strings.Contains(destBase, ".") {
				filename = destBase
			}
		}
	}
	if filename == "" || filename == "Queued" {
		filename = orchestrator.InferFilenameFromURL(d.URL)
	}

	cat, err := config.GetCategoryForFile(filename, m.Settings.Categories.Categories)
	if filter == "Uncategorized" {
		return err != nil || cat == nil
	}

	return err == nil && cat != nil && cat.Name == filter
}

func (m RootModel) categoryLabel(d *DownloadModel) string {
	if m.Settings == nil || !config.Resolve[bool](m.Settings.Categories.CategoryEnabled) {
		return ""
	}
	if d.categoryOverride != nil {
		return *d.categoryOverride
	}
	filename := strings.TrimSpace(d.Filename)
	if filename == "" || filename == "Queued" {
		if d.Destination != "" {
			if destBase := strings.TrimSpace(filepath.Base(d.Destination)); strings.Contains(destBase, ".") {
				filename = destBase
			}
		}
	}
	if filename == "" || filename == "Queued" {
		filename = orchestrator.InferFilenameFromURL(d.URL)
	}
	cat, err := config.GetCategoryForFile(filename, m.Settings.Categories.Categories)
	if err != nil || cat == nil {
		return ""
	}
	return cat.Name
}

// newFilepicker creates a fresh filepicker instance with consistent settings.
// This is necessary to avoid cursor desync issues that cause "index out of range"
// panics when navigating directories (especially on Windows).
// See: https://github.com/charmbracelet/bubbles/issues/864
func newFilepicker(currentDir string) filepicker.Model {
	fp := filepicker.New()
	fp.CurrentDirectory = currentDir
	fp.DirAllowed = true
	fp.FileAllowed = false
	fp.ShowHidden = false
	fp.ShowSize = true
	fp.ShowPermissions = true
	fp.SetHeight(FilePickerHeight)

	// Re-bind Select and Open to '.' per user preference.
	// We also keep 'right' for Open to allow directory navigation.
	fp.KeyMap.Select = key.NewBinding(key.WithKeys("."))
	fp.KeyMap.Open = key.NewBinding(key.WithKeys(".", "right"))
	// Keep ESC reserved for dismissing the modal; use left/backspace/h to go up.
	fp.KeyMap.Back = key.NewBinding(key.WithKeys("h", "backspace", "left"))

	applyFilepickerTheme(&fp)

	return fp
}

// ApplyTheme applies the selected theme mode
func (m *RootModel) ApplyTheme(mode int, path string) {
	applyColorModeForTheme(mode, path, m.InitialDarkBackground)
	m.refreshThemeCaches()
}

func applyColorModeForTheme(mode int, themePath string, initialDarkBackground bool) {
	isDark := initialDarkBackground

	switch mode {
	case config.ThemeLight:
		isDark = false
	case config.ThemeDark:
		isDark = true
	}

	colors.LoadTheme(themePath, isDark)
}

func (m *RootModel) refreshThemeCaches() {
	rebuildStyles()
	m.help.Styles.ShortKey = lipgloss.NewStyle().Foreground(colors.LightGray())
	m.help.Styles.ShortDesc = lipgloss.NewStyle().Foreground(colors.LightGray())
	m.help.Styles.FullKey = lipgloss.NewStyle().Foreground(colors.Pink())
	m.help.Styles.FullDesc = lipgloss.NewStyle().Foreground(colors.LightGray())
	m.help.Styles.ShortSeparator = lipgloss.NewStyle().Foreground(colors.Gray())
	m.help.Styles.FullSeparator = lipgloss.NewStyle().Foreground(colors.Gray())
	m.help.Styles.Ellipsis = lipgloss.NewStyle().Foreground(colors.Gray())
	applyListTheme(&m.list)
	applyFilepickerTheme(&m.filepicker)
	for i := range m.inputs {
		applyTextinputTheme(&m.inputs[i])
	}
	for _, input := range []*textinput.Model{&m.SettingsInput, &m.searchInput, &m.helpSearchInput, &m.settingsSearchInput, &m.urlUpdateInput} {
		applyTextinputTheme(input)
	}
	for i := range m.catMgrInputs {
		applyTextinputTheme(&m.catMgrInputs[i])
	}
	m.spinner.Style = lipgloss.NewStyle().Foreground(colors.Pink())
	m.refreshLogViewportContent()
	m.logoCache = ""
	if m.headerBoxCache != nil {
		m.headerBoxCache.Invalidate()
	}
	if m.logBoxCache != nil {
		m.logBoxCache.Invalidate()
	}
	if m.listBoxCache != nil {
		m.listBoxCache.Invalidate()
	}
	if m.graphBoxCache != nil {
		m.graphBoxCache.Invalidate()
	}
	if m.chunkMapCache != nil {
		m.chunkMapCache.Invalidate()
	}
	if m.detailsPaneCache != nil {
		m.detailsPaneCache.Invalidate()
	}
	if m.graphRenderer != nil {
		m.graphRenderer.InvalidateCache()
	}
	// Recolor existing bars without losing their animation or current percentage.
	for _, d := range m.downloads {
		applyProgressTheme(&d.progress)
	}
}

func applyProgressTheme(p *progress.Model) {
	// The default fill character is a half block. Two identical blend stops
	// paint both its foreground and background, preserving a continuous bar.
	progress.WithColors(colors.Pink())(p)
	progress.WithColors(colors.Pink(), colors.Pink())(p)
	progress.WithScaled(true)(p)
	p.EmptyColor = colors.Gray()
	p.PercentageStyle = lipgloss.NewStyle().Foreground(colors.Foreground())
}

func applyTextinputTheme(input *textinput.Model) {
	styles := input.Styles()
	for _, state := range []*textinput.StyleState{&styles.Focused, &styles.Blurred} {
		state.Text = state.Text.Foreground(colors.Foreground())
		state.Prompt = state.Prompt.Foreground(colors.Cyan())
		state.Placeholder = state.Placeholder.Foreground(colors.LightGray())
		state.Suggestion = state.Suggestion.Foreground(colors.LightGray())
	}
	styles.Cursor.Color = colors.Pink()
	input.SetStyles(styles)
}

func applyFilepickerTheme(fp *filepicker.Model) {
	if fp == nil {
		return
	}

	fp.Styles.Cursor = lipgloss.NewStyle().Foreground(colors.Pink())
	fp.Styles.DisabledCursor = lipgloss.NewStyle().Foreground(colors.Gray())
	fp.Styles.Symlink = lipgloss.NewStyle().Foreground(colors.Cyan())
	fp.Styles.Directory = lipgloss.NewStyle().Foreground(colors.Blue())
	fp.Styles.File = lipgloss.NewStyle().Foreground(colors.LightGray())
	fp.Styles.DisabledFile = lipgloss.NewStyle().Foreground(colors.Gray())
	fp.Styles.Permission = lipgloss.NewStyle().Foreground(colors.Gray())
	fp.Styles.Selected = lipgloss.NewStyle().Foreground(colors.Pink()).Bold(true)
	fp.Styles.DisabledSelected = lipgloss.NewStyle().Foreground(colors.LightGray())
	fp.Styles.FileSize = lipgloss.NewStyle().Foreground(colors.Gray()).Width(7).Align(lipgloss.Right)
	fp.Styles.EmptyDirectory = lipgloss.NewStyle().Foreground(colors.Gray()).Padding(0, 2)
}

func (m RootModel) isResizing() bool {
	return time.Since(m.lastResizeTime) < 200*time.Millisecond
}

// downloadModelFromStatus is shared by initial loading and event-loss recovery.
func downloadModelFromStatus(s types.DownloadStatus, autoResume bool) *DownloadModel {
	dm := NewDownloadModel(s.ID, s.URL, s.Filename, s.TotalSize)
	dm.moving = s.Moving
	dm.processing, dm.hookError = s.Processing, s.HookError
	dm.processed = s.Processed
	dm.fileMissing = s.FileMissing
	dm.categoryOverride = s.CategoryOverride
	dm.phase = s.Phase
	if s.Status == "verifying" || s.Status == "finalizing" {
		dm.phase = s.Status
	}
	if dm.phase == "verifying" || dm.phase == "finalizing" {
		dm.started = true
	}
	dm.Downloaded = s.Downloaded
	if s.DestPath != "" {
		dm.Destination = s.DestPath
	} else {
		dm.Destination = s.Filename // Fallback
	}
	// Status mapping
	switch s.Status {
	case "completed":
		dm.done = true
		dm.started = true
		dm.progress.SetPercent(1.0)
	case "error":
		dm.done = true
		dm.started = true
		if s.Error != "" {
			dm.err = errors.New(s.Error)
		} else {
			dm.err = errors.New("download failed")
		}
	case "pausing":
		dm.pausing = true
		dm.started = true
	case "paused":
		dm.paused = true
		dm.resuming = autoResume && s.ErrorCode != types.Interrupted
		if s.ErrorCode == types.Interrupted {
			dm.phase = types.Interrupted
		}
		dm.started = true
	case "queued":
		// Always resume queued items
		dm.resuming = true
		dm.paused = true // Will update when resume event received
		dm.started = false
	case "downloading":
		dm.started = true
		dm.receivedBytes = s.ReceivedBytes
	}

	if s.TotalSize > 0 {
		dm.progress.SetPercent(s.Progress / 100.0)
	}
	if s.Status == "completed" && s.AvgSpeed > 0 {
		dm.Speed = s.AvgSpeed
	} else if s.Status == "downloading" && transferui.FiniteRate(s.Speed) {
		dm.Speed = s.Speed
	}
	if s.Status == "completed" && s.TimeTaken > 0 {
		dm.Elapsed = time.Duration(s.TimeTaken) * time.Millisecond
	}
	dm.RateLimit = s.RateLimit
	dm.RateLimitSet = s.RateLimitSet

	return dm
}
