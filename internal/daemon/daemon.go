// Package daemon manages the Belay daemon lifecycle, coordinating the watcher,
// event log, index, session registry, and API server.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidparkercodes/belay/internal/api"
	"github.com/davidparkercodes/belay/internal/config"
	"github.com/davidparkercodes/belay/internal/eventlog"
	gitbridge "github.com/davidparkercodes/belay/internal/git"
	"github.com/davidparkercodes/belay/internal/ignore"
	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/schema"
	"github.com/davidparkercodes/belay/internal/session"
	"github.com/davidparkercodes/belay/internal/spool"
	"github.com/davidparkercodes/belay/internal/store"
	"github.com/davidparkercodes/belay/internal/watcher"
)

// Daemon is the main Belay process that watches for file changes, attributes them
// to AI sessions, and persists events to the log and index.
type Daemon struct {
	cfg              *config.Config
	version          string
	objStore         *store.Store
	logWriter        *eventlog.Writer
	idx              *index.Index
	matcher          *ignore.Matcher
	watcher          *watcher.Watcher
	registry         *session.Registry
	apiServer        *api.Server
	projector        *projector
	logger           *log.Logger
	sessionFilesMu   sync.RWMutex
	sessionFiles     map[string]map[string]bool
	stopCheckpoint   chan struct{}
	checkpointDone   chan struct{}
	stopCleanup      chan struct{}
	cleanupDone      chan struct{}
	stopCompaction   chan struct{}
	compactionDone   chan struct{}
	stopSpool        chan struct{}
	spoolDone        chan struct{}
	stopWatchdog     chan struct{}
	watchdogDone     chan struct{}
	watchdogRestarts int
	burst            *burstDetector
	pidLock          *pidLock
	logFile          *rotatingFile

	eventMu       sync.Mutex
	stopMigration chan struct{}
	migrationDone chan struct{}

	compactionMu      sync.Mutex
	compactionRunning bool
	lastCompactionAt  time.Time
	lastCompaction    *store.CompactionResult
	lastCompactionErr string

	stopScrub chan struct{}
	scrubDone chan struct{}

	launchPath      string
	restartCh       chan string
	updateCancel    func()
	updateDone      chan struct{}
	binaryWatch     *binaryWatch
	stopBinaryWatch chan struct{}
	binaryWatchDone chan struct{}
	migrating       atomic.Bool
	updating        atomic.Bool

	activity activityTracker
}

// compactionStartupSettle is how long after startup the first compaction check waits,
// so it does not compete with index warmup and the initial watcher scan.
const compactionStartupSettle = 2 * time.Minute

// compactionPoll is how often the compaction loop compares wall-clock time against the
// configured interval. A short poll (rather than one long ticker) is what makes the
// schedule survive laptop sleep and daemon restarts.
const compactionPoll = time.Minute

const duplicateEventWindow = 10 * time.Second

// New creates a new Daemon with the given configuration.
func New(cfg *config.Config, version string) (*Daemon, error) {
	d := &Daemon{
		cfg:     cfg,
		version: version,
	}

	var out io.Writer = os.Stderr
	if lf, err := openRotatingFile(cfg.LogPath(), int64(cfg.Daemon.LogMaxSizeMB)*1024*1024, cfg.Daemon.LogMaxFiles); err == nil {
		d.logFile = lf
		out = io.MultiWriter(os.Stderr, lf)
	}
	d.logger = log.New(out, "[belay] ", log.LstdFlags)
	return d, nil
}

// Run initializes all subsystems and blocks until a SIGINT or SIGTERM is received.
// On the first signal, a graceful shutdown begins with a configurable timeout.
// If a second signal arrives during cleanup, the daemon force-exits immediately.
func (d *Daemon) Run() error {
	d.logger.Println("starting Belay daemon...")
	d.launchPath = launchPathFor(os.Args[0], exec.LookPath)

	sigCh := shutdownSignalChannel()

	lock, err := acquirePIDLock(d.cfg.PIDPath())
	if err != nil {
		return err
	}
	d.pidLock = lock

	if err := d.waitForStore(sigCh, storeRetryInterval); err != nil {
		d.pidLock.Release()
		if errors.Is(err, errShutdownWhileLocked) {
			return nil
		}
		return fmt.Errorf("init: %w", err)
	}

	if err := d.init(); err != nil {
		d.pidLock.Release()
		d.cleanup()
		return fmt.Errorf("init: %w", err)
	}

	d.registry.Start()

	if err := d.watcher.Start(); err != nil {
		d.pidLock.Release()
		d.cleanup()
		return fmt.Errorf("start watcher: %w", err)
	}

	d.projector = newProjector(d)
	d.projector.Start()

	d.apiServer = api.New(d.cfg, d.idx, d.objStore, d.registry, d.logger, d.HandleRecordedEvent, d.version, d)
	if err := d.apiServer.Start(); err != nil {
		d.logger.Printf("warning: API server failed to start: %v", err)
	}

	d.requeueBadSpool()
	d.drainSpool()
	d.stopSpool = make(chan struct{})
	d.spoolDone = make(chan struct{})
	go d.runSpoolLoop()

	d.stopWatchdog = make(chan struct{})
	d.watchdogDone = make(chan struct{})
	go d.runWatchdog()

	d.startMigration()
	d.startUpdateLoops()

	d.logger.Printf("daemon running (PID %d), watching %s", os.Getpid(), d.cfg.ProjectRoot)
	d.logger.Printf("session detectors: %v", d.registry.DetectorNames())

	var restartPath string
	select {
	case sig := <-sigCh:
		d.logger.Printf("received %v, starting graceful shutdown...", sig)
	case restartPath = <-d.restartCh:
		d.logger.Printf("shutting down to restart into %s (PID stays %d)", restartPath, os.Getpid())
	}

	// Determine shutdown timeout.
	timeout := time.Duration(d.cfg.Daemon.ShutdownTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultShutdownTimeoutSec) * time.Second
	}

	// Start cleanup in a goroutine so we can enforce the timeout and detect
	// a second signal (force-exit).
	cleanupDone := make(chan struct{})
	go func() {
		d.cleanup()
		if restartPath == "" {
			d.pidLock.Release()
		}
		close(cleanupDone)
	}()

	select {
	case <-cleanupDone:
		if restartPath != "" {
			return d.restart(restartPath)
		}
		d.logger.Println("graceful shutdown complete")
		return nil
	case <-time.After(timeout):
		d.logger.Printf("shutdown timed out after %s, force-exiting", timeout)
		os.Exit(1)
		return nil // unreachable
	case sig := <-sigCh:
		d.logger.Printf("received second signal %v during shutdown, force-exiting", sig)
		os.Exit(1)
		return nil // unreachable
	}
}

func (d *Daemon) init() error {
	var err error

	if d.objStore == nil {
		d.objStore, err = store.OpenConfig(d.cfg)
		if err != nil {
			return fmt.Errorf("init object store: %w", err)
		}
	}

	d.logWriter, err = eventlog.NewWriter(d.cfg.EventsDir(), d.cfg.Storage.SegmentMaxBytes)
	if err != nil {
		return fmt.Errorf("init event log: %w", err)
	}

	d.idx, err = index.Open(d.cfg.IndexPath())
	if err != nil {
		return fmt.Errorf("init index: %w", err)
	}

	// Check index integrity; auto-rebuild if corrupted
	if err := index.CheckIntegrity(d.cfg.IndexPath()); err != nil {
		d.logger.Printf("WARNING: index integrity check failed: %v", err)
		d.logger.Printf("auto-rebuilding index from event log...")
		d.idx.Close()
		d.idx = nil

		result, rebuildErr := index.Rebuild(d.cfg.IndexPath(), d.cfg.EventsDir(), d.logger)
		if rebuildErr != nil {
			return fmt.Errorf("auto-rebuild index failed: %w", rebuildErr)
		}

		d.logger.Printf("index rebuilt: %d events, %d sessions, %d corrupted frames skipped (%s)",
			result.EventsIndexed, result.SessionsRebuilt, result.CorruptedSkipped, result.Elapsed.Round(time.Millisecond))

		// Re-open the freshly rebuilt index
		d.idx, err = index.Open(d.cfg.IndexPath())
		if err != nil {
			return fmt.Errorf("re-open rebuilt index: %w", err)
		}
	}

	d.matcher, err = ignore.NewMatcher(d.cfg.ProjectRoot)
	if err != nil {
		return fmt.Errorf("init ignore matcher: %w", err)
	}

	d.sessionFiles = make(map[string]map[string]bool)

	claudeDetector := session.NewClaudeDetector(d.cfg.ProjectRoot)
	cursorDetector := session.NewCursorDetector(d.cfg.ProjectRoot)
	windsurfDetector := session.NewWindsurfDetector(d.cfg.ProjectRoot)
	aiderDetector := session.NewAiderDetector(d.cfg.ProjectRoot)
	copilotDetector := session.NewCopilotDetector(d.cfg.ProjectRoot)
	d.registry = session.NewRegistry(claudeDetector, cursorDetector, windsurfDetector, aiderDetector, copilotDetector)

	d.registry.SetOnSessionStart(func(s *schema.Session) {
		d.logger.Printf("session started: %s (%s, PID %d)", s.SessionID, s.ToolName, s.PID)
		d.fillGitState(s)
		if err := d.idx.UpsertSession(s); err != nil {
			d.logger.Printf("warning: index session start failed: %v", err)
		}
		d.noteSessionStart(s)

		metaEvent := &schema.Event{
			EventID:   schema.NewEventID(),
			Version:   schema.SchemaVersion,
			FilePath:  ".belay/sessions",
			Op:        schema.OpCreate,
			SessionID: s.SessionID,
			Metadata: map[string]string{
				"event_type": "session_start",
				"tool_name":  s.ToolName,
				"pid":        strconv.Itoa(s.PID),
			},
		}
		for _, k := range []string{schema.SessionKeyGitBranch, schema.SessionKeyGitHead} {
			if v := s.Meta(k); v != "" {
				metaEvent.Metadata[k] = v
			}
		}
		metaEvent.SetTimestamp(time.Now())
		_ = d.logWriter.Append(metaEvent)
	})

	d.registry.SetOnSessionEnd(func(s *schema.Session) {
		d.logger.Printf("session ended: %s (%s, status: %s)", s.SessionID, s.ToolName, s.Status.String())
		if err := d.idx.UpsertSession(s); err != nil {
			d.logger.Printf("warning: index session end failed: %v", err)
		}
		d.noteSessionEnd(s)

		metaEvent := &schema.Event{
			EventID:   schema.NewEventID(),
			Version:   schema.SchemaVersion,
			FilePath:  ".belay/sessions",
			Op:        schema.OpModify,
			SessionID: s.SessionID,
			Metadata: map[string]string{
				"event_type": "session_end",
				"tool_name":  s.ToolName,
				"status":     s.Status.String(),
			},
		}
		metaEvent.SetTimestamp(time.Now())
		_ = d.logWriter.Append(metaEvent)

		d.sessionFilesMu.Lock()
		delete(d.sessionFiles, s.SessionID)
		d.sessionFilesMu.Unlock()
	})

	d.seedSessionAliases()

	d.burst = newBurstDetector(func(event *schema.Event) {
		d.processEvent(event)
	})

	d.watcher, err = watcher.New(d.cfg, d.objStore, d.matcher)
	if err != nil {
		return fmt.Errorf("init watcher: %w", err)
	}

	d.watcher.OnEvent(func(event *schema.Event) {
		d.handleEvent(event)
	})

	d.stopCheckpoint = make(chan struct{})
	d.checkpointDone = make(chan struct{})
	go d.runCheckpointLoop()

	d.cleanupStaleSessions()

	d.stopCleanup = make(chan struct{})
	d.cleanupDone = make(chan struct{})
	go d.runSessionCleanupLoop()

	d.stopCompaction = make(chan struct{})
	d.compactionDone = make(chan struct{})
	go d.runCompactionLoop()

	d.startScrubLoop()

	return nil
}

func (d *Daemon) handleEvent(event *schema.Event) {
	if event.SessionID == "" {
		writeEvent := &session.FileWriteEvent{
			FilePath:  event.FilePath,
			Operation: event.Op,
			Timestamp: event.Timestamp(),
			Size:      event.ContentSize,
		}
		sid, conf, method := d.registry.Attribute(writeEvent)
		if sid != "" {
			event.SessionID = sid
			event.AttributionConfidence = conf
			event.Attribution = method
		}
	}

	if d.burst != nil && d.burst.handle(event) {
		return
	}

	d.processEvent(event)
}

func (d *Daemon) processEvent(event *schema.Event) {
	d.eventMu.Lock()
	defer d.eventMu.Unlock()
	d.processEventLocked(event)
}

func (d *Daemon) processEventLocked(event *schema.Event) {
	diffBase := ""
	if event.FilePath != "" && event.Op != schema.OpCheckpoint {
		prev, err := d.idx.LatestEvent(event.FilePath)
		if err == nil && prev != nil {
			if d.isDuplicateEvent(event, prev) {
				d.mergeDuplicate(event, prev)
				return
			}
			if event.PreviousHash == "" && event.Op != schema.OpCreate {
				event.PreviousHash = prev.ContentHash
			}
			if prev.Op != schema.OpDelete {
				diffBase = prev.ContentHash
			}
		}
	}
	if event.PreviousHash != "" {
		diffBase = event.PreviousHash
	}

	d.enrichEvent(event, diffBase)

	if err := d.logWriter.Append(event); err != nil {
		d.logger.Printf("error writing event for %s: %v", event.FilePath, err)
		return
	}

	segFile := d.logWriter.CurrentSegment()
	segOffset := d.logWriter.CurrentOffset()
	if err := d.idx.IndexEvent(event, segFile, segOffset); err != nil {
		d.logger.Printf("warning: index event failed: %v", err)
	}
	if cursor, err := d.idx.CursorFor(index.FeedEvent, event.EventID); err == nil {
		event.Cursor = cursor
	}

	if event.SessionID != "" {
		s := d.registry.GetSession(event.SessionID)
		if s == nil {
			s, _ = d.idx.GetSession(event.SessionID)
		}
		isNew := s == nil
		if s == nil {
			toolName := "unknown"
			if event.Metadata != nil {
				if tn, ok := event.Metadata["tool_name"]; ok {
					toolName = tn
				}
			}
			s = &schema.Session{
				SessionID: event.SessionID,
				ToolName:  toolName,
				Status:    schema.SessionActive,
				StartedAt: event.Timestamp(),
			}
			d.fillGitState(s)
			d.logger.Printf("auto-registered hook session: %s (%s)", event.SessionID, toolName)
		}
		applyEventToSession(s, event)
		s.EventCount++
		if !d.sessionHasFile(event.SessionID, event.FilePath) {
			s.FilesChanged++
		}
		d.trackSessionFile(event.SessionID, event.FilePath)
		_ = d.idx.UpsertSession(s)
		if isNew {
			d.noteSessionStart(s)
		}
	}

	d.broadcastEvent("file_event", event, true)
}

// The watcher and a tool hook both report the same write: identical content, same
// session, moments apart. Keeping one copy is enough for history and keeps event
// counts honest.
func (d *Daemon) isDuplicateEvent(event, prev *schema.Event) bool {
	if event.ContentHash == "" || event.ContentHash != prev.ContentHash {
		return false
	}
	if !sameWriteClass(event.Op, prev.Op) || event.SessionID == "" || event.SessionID != prev.SessionID {
		return false
	}
	delta := event.TimestampNano - prev.TimestampNano
	if delta < 0 {
		delta = -delta
	}
	return delta <= duplicateEventWindow.Nanoseconds()
}

// The watcher reports a brand-new file as MODIFY when the kernel coalesces its
// create and write, while the hook says CREATE; both describe the same write.
func sameWriteClass(a, b schema.Operation) bool {
	isWrite := func(op schema.Operation) bool { return op == schema.OpCreate || op == schema.OpModify }
	return a == b || (isWrite(a) && isWrite(b))
}

func (d *Daemon) LinkSession(pid int, sessionID, toolName string) []session.AliasLink {
	links := d.registry.LinkAlias(pid, sessionID, toolName)
	for _, l := range links {
		if err := d.idx.SetSessionMetadata(l.ProcessSession, session.LinkedSessionKey, l.SessionID); err != nil {
			d.logger.Printf("warning: persist session link %s -> %s: %v", l.ProcessSession, l.SessionID, err)
			continue
		}
		d.logger.Printf("session %s (PID %d) linked to %s", l.ProcessSession, l.PID, l.SessionID)
	}
	return links
}

func (d *Daemon) seedSessionAliases() {
	sessions, err := d.idx.ListSessions(true, 0, 0)
	if err != nil {
		return
	}
	d.registry.SeedAliases(sessions)
}

func (d *Daemon) sessionHasFile(sessionID, filePath string) bool {
	d.sessionFilesMu.RLock()
	defer d.sessionFilesMu.RUnlock()
	files, ok := d.sessionFiles[sessionID]
	if !ok {
		return false
	}
	return files[filePath]
}

func (d *Daemon) trackSessionFile(sessionID, filePath string) {
	d.sessionFilesMu.Lock()
	defer d.sessionFilesMu.Unlock()
	files, ok := d.sessionFiles[sessionID]
	if !ok {
		files = make(map[string]bool)
		d.sessionFiles[sessionID] = files
	}
	files[filePath] = true
}

// HandleRecordedEvent processes an event pushed via the HTTP API record endpoint.
func (d *Daemon) HandleRecordedEvent(event *schema.Event) {
	d.handleEvent(event)
}

func (d *Daemon) runSpoolLoop() {
	defer close(d.spoolDone)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d.drainSpool()
		case <-d.stopSpool:
			return
		}
	}
}

func (d *Daemon) drainSpool() {
	d.publishSpoolRecipient()
	n, err := spool.DrainEntries(d.cfg.SpoolDir(), d.ingestSpooled)
	if err != nil {
		d.logger.Printf("warning: spool drain failed: %v", err)
		return
	}
	if n > 0 {
		d.logger.Printf("indexed %d spooled event(s) recorded while the daemon was unreachable", n)
	}
}

func (d *Daemon) runCheckpointLoop() {
	defer close(d.checkpointDone)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			start := time.Now()
			if err := d.idx.Checkpoint(); err != nil {
				d.logger.Printf("warning: WAL checkpoint failed: %v", err)
			} else {
				d.logger.Printf("WAL checkpoint completed in %s", time.Since(start).Round(time.Millisecond))
			}
		case <-d.stopCheckpoint:
			return
		}
	}
}

// hookSessionIdleTimeout is how long a session with no owning process (one created by hook
// records) may go without a new event before cleanup closes it.
const hookSessionIdleTimeout = 30 * time.Minute

func (d *Daemon) runSessionCleanupLoop() {
	defer close(d.cleanupDone)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d.cleanupStaleSessions()
		case <-d.stopCleanup:
			return
		}
	}
}

func (d *Daemon) cleanupStaleSessions() {
	active, err := d.idx.AllActiveSessions()
	if err != nil {
		d.logger.Printf("[SESSION-CLEANUP] error querying active sessions: %v", err)
		return
	}

	if len(active) == 0 {
		return
	}

	now := time.Now()
	cleaned := 0
	for _, s := range active {
		if s.PID == 0 {
			last, err := d.idx.SessionLastActivity(s.SessionID)
			if err != nil {
				d.logger.Printf("[SESSION-CLEANUP] error reading activity for session %s: %v", s.SessionID, err)
				continue
			}
			if now.Sub(last) < hookSessionIdleTimeout {
				continue
			}
		} else if isProcessAlive(s.PID) {
			continue
		}
		if err := d.idx.MarkSessionEnded(s.SessionID, now); err != nil {
			d.logger.Printf("[SESSION-CLEANUP] error ending session %s: %v", s.SessionID, err)
			continue
		}
		if ended, err := d.idx.GetSession(s.SessionID); err == nil {
			d.noteSessionEnd(ended)
		}
		cleaned++
		d.sessionFilesMu.Lock()
		delete(d.sessionFiles, s.SessionID)
		d.sessionFilesMu.Unlock()
	}

	if cleaned > 0 {
		d.logger.Printf("session cleanup: marked %d stale sessions as ended", cleaned)
	}
}

func (d *Daemon) runCompactionLoop() {
	defer close(d.compactionDone)

	d.loadCompactionState()

	select {
	case <-time.After(compactionStartupSettle):
	case <-d.stopCompaction:
		return
	}
	d.compactIfDue()

	ticker := time.NewTicker(compactionPoll)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d.compactIfDue()
		case <-d.stopCompaction:
			return
		}
	}
}

func (d *Daemon) loadCompactionState() {
	if v, err := d.idx.GetMeta(index.MetaLastCompactionAt); err == nil && v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			d.compactionMu.Lock()
			d.lastCompactionAt = t
			d.compactionMu.Unlock()
		}
	}
	if v, err := d.idx.GetMeta(index.MetaLastCompactionResult); err == nil && v != "" {
		var r store.CompactionResult
		if json.Unmarshal([]byte(v), &r) == nil {
			d.compactionMu.Lock()
			d.lastCompaction = &r
			d.compactionMu.Unlock()
		}
	}
}

func (d *Daemon) compactIfDue() {
	d.compactionMu.Lock()
	due := time.Since(d.lastCompactionAt) >= d.cfg.Retention.CompactionInterval()
	d.compactionMu.Unlock()
	if !due {
		return
	}
	if _, err := d.RunCompactionNow(false); err != nil && !errors.Is(err, errCompactionInProgress) {
		d.logger.Printf("auto-compaction failed: %v", err)
	}
}

var errCompactionInProgress = errors.New("compaction already in progress")

// RunCompactionNow runs a full retention pass immediately. A dry run reports what would
// change without touching the store or the schedule. Concurrent calls are rejected.
func (d *Daemon) RunCompactionNow(dryRun bool) (*store.CompactionResult, error) {
	d.compactionMu.Lock()
	if d.compactionRunning {
		d.compactionMu.Unlock()
		return nil, errCompactionInProgress
	}
	d.compactionRunning = true
	d.compactionMu.Unlock()

	defer func() {
		d.compactionMu.Lock()
		d.compactionRunning = false
		d.compactionMu.Unlock()
	}()

	start := time.Now()
	compactor := store.NewCompactor(d.idx, d.objStore, &d.cfg.Retention, dryRun)
	compactor.SetEventsDir(d.cfg.EventsDir())
	compactor.SetLogger(d.logger.Printf)
	result, err := compactor.RunCompaction()

	if dryRun {
		return result, err
	}

	d.compactionMu.Lock()
	d.lastCompactionAt = start
	if err != nil {
		d.lastCompactionErr = err.Error()
	} else {
		d.lastCompactionErr = ""
		d.lastCompaction = result
	}
	d.compactionMu.Unlock()

	_ = d.idx.SetMeta(index.MetaLastCompactionAt, start.Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	if data, jerr := json.Marshal(result); jerr == nil {
		_ = d.idx.SetMeta(index.MetaLastCompactionResult, string(data))
	}

	d.logger.Printf("compaction: reviewed %d events, removed %d, freed %s (%d objects, %s) in %s",
		result.EventsReviewed, result.EventsRemoved, formatBytes(result.BytesFreed),
		result.ObjectsFreed, segmentSummary(result), time.Since(start).Round(time.Millisecond))
	return result, nil
}

func segmentSummary(r *store.CompactionResult) string {
	if r.Segments == nil {
		return "segments off"
	}
	return fmt.Sprintf("%d segments rewritten, %d deleted", r.Segments.SegmentsRewritten, r.Segments.SegmentsDeleted)
}

// CompactionStatus reports the compaction schedule and the outcome of the last run.
func (d *Daemon) EnqueueProjection(job gitbridge.ProjectionJob) (int, bool) {
	if d.projector == nil {
		return 0, false
	}
	return d.projector.Enqueue(job)
}

func (d *Daemon) ProjectionStatus() map[string]interface{} {
	if d.projector == nil {
		return map[string]interface{}{"pending": 0}
	}
	return d.projector.Status()
}

func (d *Daemon) CompactionStatus() map[string]interface{} {
	d.compactionMu.Lock()
	defer d.compactionMu.Unlock()

	interval := d.cfg.Retention.CompactionInterval()
	status := map[string]interface{}{
		"interval": interval.String(),
		"running":  d.compactionRunning,
	}
	if !d.lastCompactionAt.IsZero() {
		status["last_run_at"] = d.lastCompactionAt.Format(time.RFC3339)
		status["next_run_at"] = d.lastCompactionAt.Add(interval).Format(time.RFC3339)
	} else {
		status["next_run_at"] = "pending (startup)"
	}
	if d.lastCompactionErr != "" {
		status["last_error"] = d.lastCompactionErr
	}
	if d.lastCompaction != nil {
		status["last_result"] = d.lastCompaction
	}
	return status
}

func formatBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func (d *Daemon) WatcherHealth() map[string]interface{} {
	h := d.watcher.Health()
	result := map[string]interface{}{
		"status": string(h.Status),
	}
	if h.LastEventAt != nil {
		result["last_event_at"] = h.LastEventAt.Format(time.RFC3339Nano)
	}
	if h.StartedAt != nil {
		result["started_at"] = h.StartedAt.Format(time.RFC3339Nano)
	}
	if h.Error != "" {
		result["error"] = h.Error
	}
	return result
}

func (d *Daemon) OverallStatus() string {
	if d.watcher.Health().Status == watcher.StatusRunning {
		return "ok"
	}
	return "degraded"
}

func (d *Daemon) runWatchdog() {
	defer close(d.watchdogDone)
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			h := d.watcher.Health()
			if h.Status == watcher.StatusRunning {
				continue
			}

			d.watchdogRestarts++
			d.logger.Printf("watchdog: watcher is %s (error: %s), attempting restart #%d",
				h.Status, h.Error, d.watchdogRestarts)

			if err := d.watcher.Restart(); err != nil {
				d.logger.Printf("watchdog: restart failed: %v", err)
			} else {
				d.logger.Printf("watchdog: watcher restarted successfully (attempt #%d)", d.watchdogRestarts)
			}
		case <-d.stopWatchdog:
			return
		}
	}
}

// cleanup shuts down all subsystems in a safe order:
//  1. Stop the watcher (no new filesystem events)
//  2. Stop the API server (no new HTTP requests)
//  3. Stop the session registry (no new session callbacks)
//  4. Stop the periodic checkpoint loop
//  5. Flush the event log writer (fsync buffered writes to disk)
//  6. Run a final WAL checkpoint on the SQLite index
//  7. Close the SQLite index
//  8. Close the object store
//
// Each step is logged so crash investigation can see how far cleanup got.
func (d *Daemon) cleanup() {
	start := time.Now()

	if d.stopWatchdog != nil {
		d.logger.Println("shutdown: stopping watchdog...")
		close(d.stopWatchdog)
		<-d.watchdogDone
		d.logger.Println("shutdown: watchdog stopped")
	}

	d.stopUpdateLoops()

	if d.stopMigration != nil {
		d.logger.Println("shutdown: pausing store migration...")
		d.stopMigrationLoop()
	}

	if d.watcher != nil {
		d.logger.Println("shutdown: stopping file watcher...")
		if err := d.watcher.Stop(); err != nil {
			d.logger.Printf("shutdown: watcher stop error: %v", err)
		} else {
			d.logger.Println("shutdown: file watcher stopped")
		}
	}

	if d.burst != nil {
		d.logger.Println("shutdown: flushing burst buffer...")
		d.burst.stop()
		d.logger.Println("shutdown: burst buffer flushed")
	}

	// 2. Stop the API server so no new requests arrive.
	if d.apiServer != nil {
		d.logger.Println("shutdown: stopping API server...")
		if err := d.apiServer.Stop(); err != nil {
			d.logger.Printf("shutdown: API server stop error: %v", err)
		} else {
			d.logger.Println("shutdown: API server stopped")
		}
	}

	if d.projector != nil {
		d.logger.Println("shutdown: waiting for projector...")
		d.projector.Stop()
		d.logger.Println("shutdown: projector stopped")
	}

	// 3. Stop the session registry (stops polling, fires final session-end callbacks
	// which may append events to the log writer -- this must happen before log close).
	if d.registry != nil {
		d.logger.Println("shutdown: stopping session registry...")
		d.registry.Stop()
		d.logger.Println("shutdown: session registry stopped")
	}

	if d.stopSpool != nil {
		close(d.stopSpool)
		<-d.spoolDone
		d.drainSpool()
	}

	if d.stopCleanup != nil {
		d.logger.Println("shutdown: stopping session cleanup loop...")
		close(d.stopCleanup)
		<-d.cleanupDone
		d.logger.Println("shutdown: session cleanup loop stopped")
	}

	d.stopScrubLoop()

	if d.stopCompaction != nil {
		d.logger.Println("shutdown: stopping compaction loop...")
		close(d.stopCompaction)
		<-d.compactionDone
		d.logger.Println("shutdown: compaction loop stopped")
	}

	// 4. Stop the periodic WAL checkpoint loop.
	if d.stopCheckpoint != nil {
		d.logger.Println("shutdown: stopping checkpoint loop...")
		close(d.stopCheckpoint)
		<-d.checkpointDone
		d.logger.Println("shutdown: checkpoint loop stopped")
	}

	// 5. Flush and close the event log writer (fsync to ensure all events are on disk).
	if d.logWriter != nil {
		d.logger.Println("shutdown: flushing event log...")
		if err := d.logWriter.Sync(); err != nil {
			d.logger.Printf("shutdown: event log sync error: %v", err)
		}
		if err := d.logWriter.Close(); err != nil {
			d.logger.Printf("shutdown: event log close error: %v", err)
		} else {
			d.logger.Println("shutdown: event log flushed and closed")
		}
	}

	// 6. Final WAL checkpoint + close the SQLite index.
	if d.idx != nil {
		d.logger.Println("shutdown: running final WAL checkpoint...")
		if err := d.idx.Checkpoint(); err != nil {
			d.logger.Printf("shutdown: final WAL checkpoint error: %v", err)
		} else {
			d.logger.Println("shutdown: final WAL checkpoint completed")
		}

		d.logger.Println("shutdown: closing index...")
		if err := d.idx.Close(); err != nil {
			d.logger.Printf("shutdown: index close error: %v", err)
		} else {
			d.logger.Println("shutdown: index closed")
		}
	}

	// 7. Close the object store.
	if d.objStore != nil {
		d.logger.Println("shutdown: closing object store...")
		d.objStore.Close()
		d.logger.Println("shutdown: object store closed")
	}

	d.logger.Printf("shutdown: cleanup completed in %s", time.Since(start).Round(time.Millisecond))

	if d.logFile != nil {
		_ = d.logFile.Close()
	}
}

// alreadyRunningError is returned when an attempt to start the daemon fails
// because another daemon already holds the PID lock.
type alreadyRunningError struct {
	pid int
}

func (e *alreadyRunningError) Error() string {
	return fmt.Sprintf("another daemon already running (PID %d)", e.pid)
}

// IsAlreadyRunning reports whether err indicates another daemon holds the PID lock.
func IsAlreadyRunning(err error) bool {
	var e *alreadyRunningError
	return errors.As(err, &e)
}

// RunningPID returns the PID embedded in an already-running error, or 0.
func RunningPID(err error) int {
	var e *alreadyRunningError
	if errors.As(err, &e) {
		return e.pid
	}
	return 0
}

// IsRunning reports whether a daemon appears to be running by reading the PID
// file. It is advisory only -- the authoritative check is the flock acquired
// by acquirePIDLock. Stale PID files are not removed here; that is handled
// atomically by the lock-acquisition path.
func IsRunning(cfg *config.Config) (bool, int) {
	data, err := os.ReadFile(cfg.PIDPath())
	if err != nil {
		return false, 0
	}

	pid, err := strconv.Atoi(string(data))
	if err != nil {
		return false, 0
	}

	if !isProcessAlive(pid) {
		return false, 0
	}

	return true, pid
}

// Stop terminates the running daemon process and waits for it to exit.
func Stop(cfg *config.Config) error {
	running, pid := IsRunning(cfg)
	if !running {
		return fmt.Errorf("daemon is not running")
	}

	if err := terminateProcess(pid); err != nil {
		return fmt.Errorf("terminate process %d: %w", pid, err)
	}

	return waitForExit(pid, stopTimeout)
}

var stopTimeout = 15 * time.Second

func waitForExit(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for isProcessAlive(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon (PID %d) did not exit within %s", pid, timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}
