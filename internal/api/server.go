// Package api provides the HTTP REST and SSE streaming server embedded in the Belay daemon.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/davidparkercodes/belay/internal/apiclient"
	"github.com/davidparkercodes/belay/internal/config"
	"github.com/davidparkercodes/belay/internal/conflict"
	"github.com/davidparkercodes/belay/internal/dashboard"
	gitbridge "github.com/davidparkercodes/belay/internal/git"
	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/replay"
	"github.com/davidparkercodes/belay/internal/schema"
	"github.com/davidparkercodes/belay/internal/session"
	"github.com/davidparkercodes/belay/internal/store"
)

// RecordHandler is a callback for processing events pushed via the record API.
type RecordHandler func(event *schema.Event)

type WatcherHealthProvider interface {
	WatcherHealth() map[string]interface{}
	OverallStatus() string
}

// CompactionProvider exposes the daemon's retention schedule and an on-demand trigger.
type CompactionProvider interface {
	CompactionStatus() map[string]interface{}
	RunCompactionNow(dryRun bool) (*store.CompactionResult, error)
}

// ProjectionProvider is implemented by the daemon when it runs the in-process
// git projector; the API then accepts queued projection jobs.
type ProjectionProvider interface {
	EnqueueProjection(job gitbridge.ProjectionJob) (pending int, added bool)
	ProjectionStatus() map[string]interface{}
}

// Server is the HTTP API server for querying events, sessions, and streaming real-time updates.
type Server struct {
	cfg      *config.Config
	idx      *index.Index
	objStore *store.Store
	registry *session.Registry
	logger   *log.Logger
	server   *http.Server
	version  string

	port          int
	startedAt     time.Time
	rl            *rateLimiter
	watcherHealth WatcherHealthProvider

	statsCacheMu   sync.RWMutex
	statsCache     map[string]interface{}
	statsCachedAt  time.Time

	onRecord RecordHandler

	subscribersMu sync.RWMutex
	subscribers   map[string]*subscriber
}

// EventMessage is the payload sent to SSE subscribers.
type EventMessage struct {
	Type      string      `json:"type"`
	Timestamp int64       `json:"timestamp"`
	Cursor    int64       `json:"cursor,omitempty"`
	Data      interface{} `json:"data"`
}

// New creates a new API Server with the given dependencies.
func New(cfg *config.Config, idx *index.Index, objStore *store.Store, registry *session.Registry, logger *log.Logger, onRecord RecordHandler, version string, watcherHealth WatcherHealthProvider) *Server {
	return &Server{
		cfg:           cfg,
		idx:           idx,
		objStore:      objStore,
		registry:      registry,
		logger:        logger,
		onRecord:      onRecord,
		version:       version,
		watcherHealth: watcherHealth,
		subscribers:   make(map[string]*subscriber),
	}
}

// Start begins serving HTTP requests on the configured port.
func (s *Server) Start() error {
	mux := http.NewServeMux()

	s.rl = newRateLimiter(100, 100) // 100 req/s per IP, burst of 100
	handler := rateLimitMiddleware(s.rl, corsMiddleware(s.projectMiddleware(mux)))

	mux.HandleFunc("GET /api/health", s.handleHealth)

	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("GET /api/events/{id}", s.handleEventByID)
	mux.HandleFunc("POST /api/events/git", s.handleGitEvent)

	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/sessions/{id}", s.handleSession)
	mux.HandleFunc("GET /api/sessions/{id}/events", s.handleSessionEvents)
	mux.HandleFunc("GET /api/sessions/{id}/replay", s.handleSessionReplay)

	mux.HandleFunc("GET /api/files", s.handleFiles)
	mux.HandleFunc("GET /api/files/history", s.handleFileHistory)
	mux.HandleFunc("GET /api/files/content", s.handleFileContent)

	mux.HandleFunc("GET /api/conflicts", s.handleConflicts)

	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("POST /api/compact", s.handleCompact)
	mux.HandleFunc("POST /api/project", s.handleProject)
	mux.HandleFunc("GET /api/project/status", s.handleProjectStatus)
	mux.HandleFunc("POST /api/sessions/link", s.handleSessionLink)

	mux.HandleFunc("POST /api/record", s.handleRecord)
	mux.HandleFunc("POST /api/checkpoint", s.handleCheckpoint)
	mux.HandleFunc("GET /api/checkpoints", s.handleListCheckpoints)

	mux.HandleFunc("GET /api/stream", s.handleStream)

	hasDashboard := dashboard.HasAssets()
	if hasDashboard {
		mux.Handle("/", dashboard.Handler())
	}

	port := s.cfg.API.Port
	if port == 0 {
		port = 33412
	}
	host := s.cfg.API.Host
	if host == "" {
		host = "127.0.0.1"
	}

	s.startedAt = time.Now()

	s.server = &http.Server{
		Addr:        fmt.Sprintf("%s:%d", host, port),
		Handler:     handler,
		ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		if !isAddrInUse(err) {
			return fmt.Errorf("listen %s: %w", s.server.Addr, err)
		}
		fallback, fallbackErr := net.Listen("tcp", fmt.Sprintf("%s:0", host))
		if fallbackErr != nil {
			return fmt.Errorf("listen %s: %w", s.server.Addr, err)
		}
		s.logger.Printf("warning: API port %d is already in use (another Belay daemon or program); using free port %d instead", port, fallback.Addr().(*net.TCPAddr).Port)
		ln = fallback
	}
	port = ln.Addr().(*net.TCPAddr).Port
	s.port = port
	s.server.Addr = fmt.Sprintf("%s:%d", host, port)
	if err := apiclient.WritePortFile(s.cfg, port); err != nil {
		s.logger.Printf("warning: could not write %s: %v", s.cfg.APIPortPath(), err)
	}

	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		s.logger.Printf("WARNING: API server binding to %s — Belay has no authentication. Only bind to non-localhost on trusted networks.", host)
	}
	s.logger.Printf("API server listening on %s:%d", host, port)
	if hasDashboard {
		s.logger.Printf("Dashboard available at http://%s:%d/", host, port)
	}
	go func() {
		if err := s.server.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("API server error: %v", err)
		}
	}()

	return nil
}

// Stop gracefully shuts down the HTTP server with a 5-second timeout.
func (s *Server) Stop() error {
	if s.rl != nil {
		s.rl.Close()
	}
	if s.server == nil {
		return nil
	}
	apiclient.RemovePortFile(s.cfg, s.port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

// Broadcast sends an event message to all connected SSE subscribers.
func (s *Server) Broadcast(msg *EventMessage) {
	s.subscribersMu.RLock()
	defer s.subscribersMu.RUnlock()
	for _, sub := range s.subscribers {
		select {
		case sub.ch <- msg:
		default:
			sub.lagged.Store(true)
		}
	}
}


func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	overallStatus := "ok"
	resp := map[string]interface{}{
		"version":      s.version,
		"uptime":       time.Since(s.startedAt).String(),
		"project_root": s.cfg.ProjectRoot,
		"pid":          os.Getpid(),
		"port":         s.port,
	}

	if s.watcherHealth != nil {
		resp["watcher"] = s.watcherHealth.WatcherHealth()
		overallStatus = s.watcherHealth.OverallStatus()
	}

	resp["status"] = overallStatus
	writeJSON(w, resp)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := &index.Query{}

	if v := r.URL.Query().Get("since"); v != "" {
		if c, ok := parseCursor(v); ok {
			q.ByCursor = true
			q.AfterCursor = c
		} else if d, err := time.ParseDuration(v); err == nil {
			q.Since = time.Now().Add(-d).UnixNano()
		}
	}
	if v := r.URL.Query().Get("until"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			q.Until = t.UnixNano()
		}
	}
	if v := r.URL.Query().Get("file"); v != "" {
		q.FilePaths = []string{v}
	}
	if v := r.URL.Query().Get("session"); v != "" {
		q.Sessions = []string{v}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			q.Limit = n
		}
	}
	if v := r.URL.Query().Get("attribution"); v != "" {
		parts := strings.Split(v, ",")
		var attrValues []int
		for _, part := range parts {
			part = strings.TrimSpace(part)
			switch part {
			case "none":
				attrValues = append(attrValues, int(schema.AttrNone))
			case "ai":
				attrValues = append(attrValues, int(schema.AttrPID), int(schema.AttrTemporal), int(schema.AttrHeuristic), int(schema.AttrHook))
			case "git":
				attrValues = append(attrValues, int(schema.AttrGit))
			}
		}
		if len(attrValues) > 0 {
			seen := make(map[int]bool)
			var deduped []int
			for _, v := range attrValues {
				if !seen[v] {
					seen[v] = true
					deduped = append(deduped, v)
				}
			}
			q.Attributions = deduped
		}
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	q.OrderDesc = r.URL.Query().Get("order") != "asc"

	events, err := s.idx.QueryEvents(q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	resp := map[string]interface{}{
		"events": events,
		"count":  len(events),
	}
	if q.ByCursor {
		next := q.AfterCursor
		if len(events) > 0 {
			next = events[len(events)-1].Cursor
		} else if latest, err := s.idx.LatestCursor(); err == nil && latest < next {
			next = latest
		}
		resp["next_cursor"] = next
	}
	writeJSON(w, resp)
}

// parseCursor accepts a bare non-negative integer as a feed cursor; anything else
// (such as a duration like "1h") is not a cursor.
func parseCursor(v string) (int64, bool) {
	if v == "" {
		return 0, false
	}
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

func (s *Server) handleEventByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	event, err := s.idx.GetEvent(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "event not found")
		return
	}
	writeJSON(w, event)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	activeOnly := r.URL.Query().Get("active") == "true"
	minEvents := 0

	// hide_empty=true is a convenience shorthand for min_events=1
	if r.URL.Query().Get("hide_empty") == "true" {
		minEvents = 1
	}

	// min_events takes precedence over hide_empty if both are set
	if v := r.URL.Query().Get("min_events"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			minEvents = n
		}
	}

	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}

	sessions, err := s.idx.ListSessions(activeOnly, minEvents, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	jsonSessions := make([]schema.SessionJSON, 0, len(sessions))
	for _, sess := range sessions {
		jsonSessions = append(jsonSessions, sess.ToJSON())
	}

	writeJSON(w, map[string]interface{}{
		"sessions": jsonSessions,
		"count":    len(jsonSessions),
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.idx.GetSession(id)
	if err != nil {
		events, evErr := s.idx.QueryEvents(&index.Query{
			Sessions: []string{id},
			Limit:    1,
		})
		if evErr != nil || len(events) == 0 {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		toolName := "unknown"
		if events[0].Metadata != nil {
			if tn, ok := events[0].Metadata["tool_name"]; ok {
				toolName = tn
			}
		}
		sess = &schema.Session{
			SessionID: id,
			ToolName:  toolName,
			Status:    schema.SessionEnded,
			StartedAt: events[0].Timestamp(),
		}
	}
	eventCount, _ := s.idx.CountSessionEvents(id)
	sess.EventCount = eventCount
	fileCount, _ := s.idx.CountSessionFiles(id)
	sess.FilesChanged = fileCount
	agents, _ := s.idx.SessionAgents(id)
	if agents == nil {
		agents = []index.SessionAgent{}
	}
	children, _ := s.idx.ChildSessions(id)
	if children == nil {
		children = []string{}
	}
	writeJSON(w, sessionDetail{SessionJSON: sess.ToJSON(), Subagents: agents, ChildSessions: children})
}

type sessionDetail struct {
	schema.SessionJSON
	Subagents     []index.SessionAgent `json:"subagents"`
	ChildSessions []string             `json:"child_sessions"`
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	q := &index.Query{
		Sessions:  []string{id},
		OrderDesc: false,
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			q.Limit = n
		}
	}

	events, err := s.idx.QueryEvents(q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, map[string]interface{}{
		"session_id": id,
		"events":     events,
		"count":      len(events),
	})
}

func (s *Server) handleSessionReplay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	result, err := replay.ReplaySession(s.idx, s.objStore, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, result)
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	sinceStr := r.URL.Query().Get("since")
	since := time.Now().Add(-24 * time.Hour)
	if sinceStr != "" {
		if d, err := time.ParseDuration(sinceStr); err == nil {
			since = time.Now().Add(-d)
		}
	}

	q := &index.Query{
		Since:     since.UnixNano(),
		OrderDesc: true,
		Limit:     1000,
	}
	if v := r.URL.Query().Get("attribution"); v != "" {
		parts := strings.Split(v, ",")
		var attrValues []int
		for _, part := range parts {
			part = strings.TrimSpace(part)
			switch part {
			case "none":
				attrValues = append(attrValues, int(schema.AttrNone))
			case "ai":
				attrValues = append(attrValues, int(schema.AttrPID), int(schema.AttrTemporal), int(schema.AttrHeuristic), int(schema.AttrHook))
			case "git":
				attrValues = append(attrValues, int(schema.AttrGit))
			}
		}
		if len(attrValues) > 0 {
			seen := make(map[int]bool)
			var deduped []int
			for _, v := range attrValues {
				if !seen[v] {
					seen[v] = true
					deduped = append(deduped, v)
				}
			}
			q.Attributions = deduped
		}
	}
	events, err := s.idx.QueryEvents(q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	type fileInfo struct {
		Path      string `json:"path"`
		LastOp    string `json:"last_op"`
		LastTime  int64  `json:"last_time"`
		SessionID string `json:"session_id,omitempty"`
		Events    int    `json:"events"`
	}

	files := make(map[string]*fileInfo)
	for _, e := range events {
		fi, exists := files[e.FilePath]
		if !exists {
			fi = &fileInfo{
				Path:      e.FilePath,
				LastOp:    e.Op.String(),
				LastTime:  e.TimestampNano,
				SessionID: e.SessionID,
			}
			files[e.FilePath] = fi
		}
		fi.Events++
	}

	var result []*fileInfo
	for _, fi := range files {
		result = append(result, fi)
	}

	writeJSON(w, map[string]interface{}{
		"files": result,
		"count": len(result),
	})
}

func (s *Server) handleFileHistory(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path parameter required")
		return
	}

	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}

	events, err := s.idx.QueryEvents(&index.Query{
		FilePaths: []string{path},
		OrderDesc: true,
		Limit:     limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, map[string]interface{}{
		"path":   path,
		"events": events,
		"count":  len(events),
	})
}

func (s *Server) handleFileContent(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("hash")
	if hash == "" {
		writeError(w, http.StatusBadRequest, "hash parameter required")
		return
	}

	data, err := s.objStore.Get(hash)
	if err != nil {
		writeError(w, http.StatusNotFound, "content not found")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func (s *Server) handleConflicts(w http.ResponseWriter, r *http.Request) {
	sinceStr := r.URL.Query().Get("since")
	since := time.Now().Add(-24 * time.Hour)
	if sinceStr != "" {
		if d, err := time.ParseDuration(sinceStr); err == nil {
			since = time.Now().Add(-d)
		}
	}

	detector := conflict.NewDetector(s.idx, 60*time.Second)

	var conflicts []*conflict.Conflict
	var err error

	if file := r.URL.Query().Get("file"); file != "" {
		conflicts, err = detector.DetectForFile(file, since)
	} else {
		conflicts, err = detector.DetectSince(since)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, map[string]interface{}{
		"conflicts": conflicts,
		"count":     len(conflicts),
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	const statsTTL = 10 * time.Second

	s.statsCacheMu.RLock()
	if s.statsCache != nil && time.Since(s.statsCachedAt) < statsTTL {
		cached := s.statsCache
		s.statsCacheMu.RUnlock()
		writeJSON(w, cached)
		return
	}
	s.statsCacheMu.RUnlock()

	totalEvents, _ := s.idx.CountEvents()
	totalSessions, _ := s.idx.CountSessions()
	activeSessions, _ := s.idx.CountActiveSessions()

	storeBytes, objectCount, _ := s.objStore.Size()

	result := map[string]interface{}{
		"total_events":    totalEvents,
		"total_sessions":  totalSessions,
		"active_sessions": activeSessions,
		"store_bytes":     storeBytes,
		"store_objects":   objectCount,
	}
	if cp, ok := s.watcherHealth.(CompactionProvider); ok && cp != nil {
		result["compaction"] = cp.CompactionStatus()
	}

	s.statsCacheMu.Lock()
	s.statsCache = result
	s.statsCachedAt = time.Now()
	s.statsCacheMu.Unlock()

	writeJSON(w, result)
}

func (s *Server) handleProject(w http.ResponseWriter, r *http.Request) {
	pp, ok := s.watcherHealth.(ProjectionProvider)
	if !ok || pp == nil {
		writeError(w, http.StatusServiceUnavailable, "projector not available")
		return
	}
	var job gitbridge.ProjectionJob
	if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if job.SessionID == "" && !job.WorkingTree {
		writeError(w, http.StatusBadRequest, "session_id or working_tree is required")
		return
	}
	pending, added := pp.EnqueueProjection(job)
	writeJSON(w, map[string]interface{}{
		"status":  "queued",
		"added":   added,
		"pending": pending,
		"job":     job.String(),
	})
}

func (s *Server) handleProjectStatus(w http.ResponseWriter, r *http.Request) {
	pp, ok := s.watcherHealth.(ProjectionProvider)
	if !ok || pp == nil {
		writeError(w, http.StatusServiceUnavailable, "projector not available")
		return
	}
	writeJSON(w, pp.ProjectionStatus())
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	cp, ok := s.watcherHealth.(CompactionProvider)
	if !ok || cp == nil {
		writeError(w, http.StatusServiceUnavailable, "compaction not available")
		return
	}

	dryRun := r.URL.Query().Get("dry_run") == "true" || r.URL.Query().Get("dry_run") == "1"
	result, err := cp.RunCompactionNow(dryRun)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	s.statsCacheMu.Lock()
	s.statsCache = nil
	s.statsCacheMu.Unlock()

	writeJSON(w, map[string]interface{}{
		"dry_run": dryRun,
		"result":  result,
		"status":  cp.CompactionStatus(),
	})
}

// RecordRequest is the JSON payload for the POST /api/record endpoint.
type RecordRequest struct {
	FilePath  string `json:"file_path"`
	Operation string `json:"operation"`
	SessionID string `json:"session_id,omitempty"`
	ToolName  string `json:"tool_name,omitempty"`
	PID       int    `json:"pid,omitempty"`
	schema.Context
}

// SessionLinkRequest ties an agent process to the tool's own session id so
// process-attributed events resolve to that id.
type SessionLinkRequest struct {
	SessionID string `json:"session_id"`
	PID       int    `json:"pid"`
	ToolName  string `json:"tool_name,omitempty"`

	// Optional session info; any of these makes PID optional.
	Title            string `json:"title,omitempty"`
	Lifecycle        string `json:"lifecycle,omitempty"`
	WorkingDirectory string `json:"working_directory,omitempty"`
	schema.Context
}

// SessionInfo is what a tool hook can announce about a session besides its process.
type SessionInfo struct {
	SessionID        string
	ToolName         string
	WorkingDirectory string
	Title            string
	// Lifecycle is "start", "end" or empty.
	Lifecycle string
	schema.Context
}

func (r SessionLinkRequest) hasInfo() bool {
	return r.Title != "" || r.Lifecycle != "" || !r.Context.Empty()
}

// SessionInfoUpdater is implemented by the daemon to apply announced session info.
type SessionInfoUpdater interface {
	UpdateSessionInfo(info SessionInfo) (*schema.Session, error)
}

// SessionLinker is implemented by the daemon to persist process-to-session links.
type SessionLinker interface {
	LinkSession(pid int, sessionID, toolName string) []session.AliasLink
}

func (s *Server) linkSession(pid int, sessionID, toolName string) []session.AliasLink {
	if pid <= 0 || sessionID == "" {
		return nil
	}
	if linker, ok := s.watcherHealth.(SessionLinker); ok && linker != nil {
		return linker.LinkSession(pid, sessionID, toolName)
	}
	if s.registry != nil {
		return s.registry.LinkAlias(pid, sessionID, toolName)
	}
	return nil
}

func (s *Server) handleSessionLink(w http.ResponseWriter, r *http.Request) {
	var req SessionLinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.SessionID == "" || (req.PID <= 0 && !req.hasInfo()) {
		writeError(w, http.StatusBadRequest, "session_id and pid are required")
		return
	}
	if req.Lifecycle != "" && req.Lifecycle != "start" && req.Lifecycle != "end" {
		writeError(w, http.StatusBadRequest, "lifecycle must be start or end")
		return
	}
	links := s.linkSession(req.PID, req.SessionID, req.ToolName)
	linked := make([]string, 0, len(links))
	for _, l := range links {
		linked = append(linked, l.ProcessSession)
	}
	resp := map[string]interface{}{
		"status":     "linked",
		"session_id": req.SessionID,
		"pid":        req.PID,
		"linked":     linked,
	}
	if req.hasInfo() {
		updater, ok := s.watcherHealth.(SessionInfoUpdater)
		if !ok || updater == nil {
			writeError(w, http.StatusServiceUnavailable, "session info not supported")
			return
		}
		sess, err := updater.UpdateSessionInfo(SessionInfo{
			SessionID:        req.SessionID,
			ToolName:         req.ToolName,
			WorkingDirectory: req.WorkingDirectory,
			Title:            req.Title,
			Lifecycle:        req.Lifecycle,
			Context:          req.Context,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp["session"] = sess.ToJSON()
	}
	writeJSON(w, resp)
}

func (s *Server) handleRecord(w http.ResponseWriter, r *http.Request) {
	if s.onRecord == nil {
		writeError(w, http.StatusServiceUnavailable, "record handler not configured")
		return
	}

	var req RecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.FilePath == "" {
		writeError(w, http.StatusBadRequest, "file_path is required")
		return
	}
	s.linkSession(req.PID, req.SessionID, req.ToolName)

	op := schema.OpModify
	if req.Operation != "" {
		parsed, err := schema.ParseOperation(req.Operation)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		op = parsed
	}

	absPath := filepath.Join(s.cfg.ProjectRoot, filepath.Clean(req.FilePath))
	// Resolve symlinks before checking prefix to prevent symlink escapes
	realPath, evalErr := filepath.EvalSymlinks(absPath)
	if evalErr != nil {
		// file may not exist yet, fall back to cleaned path
		realPath = absPath
	}
	realRoot, evalErr := filepath.EvalSymlinks(s.cfg.ProjectRoot)
	if evalErr != nil {
		realRoot = s.cfg.ProjectRoot
	}
	if !strings.HasPrefix(realPath, realRoot+string(filepath.Separator)) && realPath != realRoot {
		writeError(w, http.StatusBadRequest, "file path escapes project root")
		return
	}
	var contentHash string
	var contentSize int64

	if op != schema.OpDelete {
		data, err := os.ReadFile(absPath)
		if err != nil {
			s.logger.Printf("record: cannot read %s: %v", req.FilePath, err)
			writeError(w, http.StatusNotFound, "cannot read file: "+err.Error())
			return
		}
		hash, size, err := s.objStore.Put(data)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "store content: "+err.Error())
			return
		}
		contentHash = hash
		contentSize = size
	}

	event := &schema.Event{
		EventID:               schema.NewEventID(),
		Version:               schema.SchemaVersion,
		FilePath:              req.FilePath,
		Op:                    op,
		ContentHash:           contentHash,
		ContentSize:           contentSize,
		SessionID:             req.SessionID,
		Attribution:           schema.AttrHook,
		AttributionConfidence: 1.0,
		Metadata: map[string]string{
			"source": "hook",
		},
	}
	if req.ToolName != "" {
		event.Metadata["tool_name"] = req.ToolName
	}
	event.ApplyContext(req.Context, true)
	event.SetTimestamp(time.Now())

	s.onRecord(event)

	writeJSON(w, map[string]interface{}{
		"status":   "recorded",
		"event_id": event.EventID,
	})
}

// CheckpointRequest is the JSON payload for the POST /api/checkpoint endpoint.
type CheckpointRequest struct {
	Label     string            `json:"label"`
	Reason    string            `json:"reason,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
	ToolName  string            `json:"tool_name,omitempty"`
	PID       int               `json:"pid,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	schema.Context
}

func (s *Server) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	if s.onRecord == nil {
		writeError(w, http.StatusServiceUnavailable, "record handler not configured")
		return
	}

	var req CheckpointRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	s.linkSession(req.PID, req.SessionID, req.ToolName)
	if req.Label == "" {
		req.Label = "checkpoint at " + time.Now().Format("2006-01-02 15:04:05")
	}
	if len(req.Label) > 256 {
		req.Label = req.Label[:256]
	}

	metadata := map[string]string{
		"source": "checkpoint",
		"label":  req.Label,
	}
	if req.Reason != "" {
		metadata["reason"] = req.Reason
	}
	if req.ToolName != "" {
		metadata["tool_name"] = req.ToolName
	}
	for k, v := range req.Metadata {
		if _, exists := metadata[k]; !exists {
			metadata[k] = v
		}
	}

	event := &schema.Event{
		EventID:               schema.NewEventID(),
		Version:               schema.SchemaVersion,
		FilePath:              "",
		Op:                    schema.OpCheckpoint,
		SessionID:             req.SessionID,
		Attribution:           schema.AttrManual,
		AttributionConfidence: 1.0,
		Metadata:              metadata,
	}
	event.ApplyContext(req.Context, true)
	event.SetTimestamp(time.Now())

	s.onRecord(event)

	writeJSON(w, map[string]interface{}{
		"status":         "recorded",
		"event_id":       event.EventID,
		"label":          req.Label,
		"timestamp_nano": event.TimestampNano,
	})
}

func (s *Server) handleListCheckpoints(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}

	events, err := s.idx.QueryEvents(&index.Query{
		Operations: []string{"CHECKPOINT"},
		OrderDesc:  true,
		Limit:      limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query checkpoints: "+err.Error())
		return
	}

	out := make([]map[string]interface{}, 0, len(events))
	for _, e := range events {
		out = append(out, map[string]interface{}{
			"event_id":       e.EventID,
			"timestamp":      e.Timestamp().Format(time.RFC3339Nano),
			"timestamp_nano": e.TimestampNano,
			"label":          e.Metadata["label"],
			"reason":         e.Metadata["reason"],
			"tool_name":      e.Metadata["tool_name"],
			"session_id":     e.SessionID,
		})
	}

	writeJSON(w, map[string]interface{}{"checkpoints": out, "count": len(out)})
}

type GitEventRequest struct {
	Operation    string `json:"operation"`
	RefFrom      string `json:"ref_from"`
	RefTo        string `json:"ref_to"`
	Branch       string `json:"branch"`
	FilesChanged int    `json:"files_changed"`
}

func (s *Server) handleGitEvent(w http.ResponseWriter, r *http.Request) {
	var req GitEventRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Operation == "" {
		writeError(w, http.StatusBadRequest, "operation is required")
		return
	}

	event := &schema.Event{
		EventID:               schema.NewEventID(),
		Version:               schema.SchemaVersion,
		FilePath:              fmt.Sprintf("[git:%s]", req.Operation),
		Op:                    schema.OpModify,
		Attribution:           schema.AttrGit,
		AttributionConfidence: 1.0,
		Metadata: map[string]string{
			"source":    "git",
			"operation": req.Operation,
		},
	}
	if req.RefFrom != "" {
		event.Metadata["ref_from"] = req.RefFrom
	}
	if req.RefTo != "" {
		event.Metadata["ref_to"] = req.RefTo
	}
	if req.Branch != "" {
		event.Metadata["branch"] = req.Branch
	}
	if req.FilesChanged > 0 {
		event.Metadata["files_changed"] = strconv.Itoa(req.FilesChanged)
	}
	event.SetTimestamp(time.Now())

	if err := s.idx.IndexEvent(event, "", 0); err != nil {
		writeError(w, http.StatusInternalServerError, "index event: "+err.Error())
		return
	}
	event.Cursor, _ = s.idx.CursorFor(index.FeedEvent, event.EventID)

	s.Broadcast(&EventMessage{
		Type:      "git_event",
		Timestamp: event.TimestampNano,
		Cursor:    event.Cursor,
		Data:      event.ToJSON(),
	})

	writeJSON(w, map[string]interface{}{
		"status":   "recorded",
		"event_id": event.EventID,
	})
}

var localOriginPattern = regexp.MustCompile(`^https?://(localhost|127\.0\.0\.1)(:\d+)?$`)

func (s *Server) Port() int {
	return s.port
}

func (s *Server) projectMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claimed := r.Header.Get(apiclient.ProjectHeader); claimed != "" && !config.SameRoot(claimed, s.cfg.ProjectRoot) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":        fmt.Sprintf("this daemon serves %s, not %s", s.cfg.ProjectRoot, claimed),
				"code":         "project_mismatch",
				"project_root": s.cfg.ProjectRoot,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAddrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "address already in use") || strings.Contains(err.Error(), "Only one usage of each socket address")
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && localOriginPattern.MatchString(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, "+apiclient.ProjectHeader)
		}

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writeError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// --- Rate Limiter ---

type ipBucket struct {
	mu        sync.Mutex
	tokens    float64
	lastCheck time.Time
}

type rateLimiter struct {
	buckets sync.Map // map[string]*ipBucket
	rate    float64  // tokens per second
	burst   float64  // max tokens (bucket capacity)
	stop    chan struct{}
}

func newRateLimiter(ratePerSec float64, burst float64) *rateLimiter {
	rl := &rateLimiter{
		rate: ratePerSec,
		burst: burst,
		stop: make(chan struct{}),
	}
	// Periodically clean up stale entries
	go func() {
		for {
			select {
			case <-time.After(60 * time.Second):
				now := time.Now()
				rl.buckets.Range(func(key, value interface{}) bool {
					b := value.(*ipBucket)
					if now.Sub(b.lastCheck) > 5*time.Minute {
						rl.buckets.Delete(key)
					}
					return true
				})
			case <-rl.stop:
				return
			}
		}
	}()
	return rl
}

// Close stops the rate limiter's cleanup goroutine.
func (rl *rateLimiter) Close() {
	close(rl.stop)
}

func (rl *rateLimiter) allow(ip string) bool {
	now := time.Now()

	val, _ := rl.buckets.LoadOrStore(ip, &ipBucket{
		tokens:    rl.burst,
		lastCheck: now,
	})
	b := val.(*ipBucket)

	b.mu.Lock()
	defer b.mu.Unlock()

	elapsed := now.Sub(b.lastCheck).Seconds()
	b.lastCheck = now
	b.tokens += elapsed * rl.rate
	if b.tokens > rl.burst {
		b.tokens = rl.burst
	}

	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func rateLimitMiddleware(rl *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip rate limiting for SSE endpoints (long-lived connections)
		if r.URL.Path == "/api/stream" {
			next.ServeHTTP(w, r)
			return
		}

		ip := r.RemoteAddr
		// Strip port from RemoteAddr
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}

		if !rl.allow(ip) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "rate limit exceeded",
			})
			return
		}

		next.ServeHTTP(w, r)
	})
}

