package daemon

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/davidparkercodes/belay/internal/api"
	"github.com/davidparkercodes/belay/internal/diffstat"
	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/schema"
)

// activityTTL bounds how long an announced tool run (for example a shell command)
// keeps tagging unhooked writes of its session.
const activityTTL = 15 * time.Minute

// revisionKey marks a re-appended copy of an event whose context was enriched
// after it was first written; rebuilds keep the last copy and count it once.
const revisionKey = "revision"

type sessionActivity struct {
	ctx schema.Context
	at  time.Time
}

type activityTracker struct {
	mu sync.Mutex
	m  map[string]sessionActivity
}

func (t *activityTracker) set(sessionID string, ctx schema.Context, at time.Time) {
	if sessionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[string]sessionActivity)
	}
	t.m[sessionID] = sessionActivity{ctx: ctx, at: at}
	for id, a := range t.m {
		if at.Sub(a.at) > activityTTL {
			delete(t.m, id)
		}
	}
}

func (t *activityTracker) get(sessionID string, at time.Time) (schema.Context, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, ok := t.m[sessionID]
	if !ok || at.Sub(a.at) > activityTTL || a.at.Sub(at) > time.Minute {
		return schema.Context{}, false
	}
	return a.ctx, true
}

func (d *Daemon) resolveSession(id string) string {
	if id == "" || d.registry == nil {
		return id
	}
	return d.registry.ResolveAlias(id)
}

// enrichEvent fills the agent context and line counts of an event before it is
// written. Hooked writes carry their own context; other writes attributed to a
// session borrow the context of the tool run the session last announced.
func (d *Daemon) enrichEvent(event *schema.Event, diffBase string) {
	if event.Op == schema.OpCheckpoint {
		if event.EditTool != "" && event.SessionID != "" {
			d.activity.set(d.resolveSession(event.SessionID), event.EventContext(), event.Timestamp())
		}
		return
	}
	if event.SessionID != "" && event.Attribution != schema.AttrHook && event.Attribution != schema.AttrGit {
		if ctx, ok := d.activity.get(d.resolveSession(event.SessionID), event.Timestamp()); ok {
			event.ApplyContext(ctx, false)
		}
	}
	if !event.HasDiffStats {
		d.computeDiffStats(event, diffBase)
	}
}

// computeDiffStats counts lines changed against base, the file's last known
// content (an editor's atomic rename can report a rewrite as a create).
func (d *Daemon) computeDiffStats(event *schema.Event, base string) {
	if d.objStore == nil || event.FilePath == "" || strings.HasPrefix(event.FilePath, "[git:") {
		return
	}
	load := func(hash string) ([]byte, bool) {
		if hash == "" {
			return nil, true
		}
		data, err := d.objStore.Get(hash)
		return data, err == nil
	}
	var oldData, newData []byte
	var ok bool
	if oldData, ok = load(base); !ok {
		return
	}
	switch event.Op {
	case schema.OpDelete:
		if base == "" {
			return
		}
	case schema.OpCreate, schema.OpModify, schema.OpRename:
		if event.ContentHash == "" || (event.Op == schema.OpModify && base == "") {
			return
		}
		if newData, ok = load(event.ContentHash); !ok {
			return
		}
	default:
		return
	}
	added, removed, ok := diffstat.Lines(oldData, newData)
	if !ok {
		return
	}
	event.LinesAdded = added
	event.LinesRemoved = removed
	event.HasDiffStats = true
}

// mergeDuplicate folds the context of a duplicate report (typically the tool hook
// arriving after the watcher saw the same write) into the event already stored.
// Hook context wins over borrowed context.
func (d *Daemon) mergeDuplicate(event, prev *schema.Event) {
	ctx := event.EventContext()
	if ctx.Empty() {
		return
	}
	if !prev.ApplyContext(ctx, event.Attribution == schema.AttrHook) {
		return
	}
	cursor := prev.Cursor
	if prev.Metadata == nil {
		prev.Metadata = make(map[string]string)
	}
	rev, _ := strconv.Atoi(prev.Metadata[revisionKey])
	prev.Metadata[revisionKey] = strconv.Itoa(rev + 1)
	if err := d.logWriter.Append(prev); err != nil {
		d.logger.Printf("warning: append enriched event %s: %v", prev.EventID, err)
		return
	}
	if err := d.idx.IndexEvent(prev, d.logWriter.CurrentSegment(), d.logWriter.CurrentOffset()); err != nil {
		d.logger.Printf("warning: index enriched event %s: %v", prev.EventID, err)
		return
	}
	prev.Cursor = cursor
	d.broadcastEvent("event_updated", prev, false)
}

// broadcastEvent publishes an event; withCursor is false for updates to an event
// already delivered, which resumable consumers must not mistake for new ones.
func (d *Daemon) broadcastEvent(msgType string, event *schema.Event, withCursor bool) {
	if d.apiServer == nil {
		return
	}
	msg := &api.EventMessage{
		Type:      msgType,
		Timestamp: event.TimestampNano,
		Data:      api.NewFileEventData(event),
	}
	if withCursor {
		msg.Cursor = event.Cursor
	}
	d.apiServer.Broadcast(msg)
}

func feedRef(sessionID string, at time.Time) string {
	return sessionID + "@" + strconv.FormatInt(at.UnixNano(), 10)
}

// noteSessionStart fills the session's repository state and publishes its start
// on the change feed. Call it once per transition into active.
func (d *Daemon) noteSessionStart(s *schema.Session) {
	if s == nil || s.SessionID == "" {
		return
	}
	d.fillGitState(s)
	at := s.StartedAt
	if at.IsZero() {
		at = time.Now()
	}
	d.publishSession(index.FeedSessionStart, "session_start", s, at)
}

// noteSessionEnd publishes a session's end on the change feed.
func (d *Daemon) noteSessionEnd(s *schema.Session) {
	if s == nil || s.SessionID == "" {
		return
	}
	at := s.EndedAt
	if at.IsZero() {
		at = time.Now()
	}
	d.publishSession(index.FeedSessionEnd, "session_end", s, at)
}

func (d *Daemon) publishSession(kind, msgType string, s *schema.Session, at time.Time) {
	if d.idx == nil {
		return
	}
	seq, added, err := d.idx.AddFeed(kind, feedRef(s.SessionID, at), at.UnixNano())
	if err != nil {
		d.logger.Printf("warning: feed %s %s: %v", kind, s.SessionID, err)
		return
	}
	if !added || d.apiServer == nil {
		return
	}
	d.apiServer.Broadcast(&api.EventMessage{
		Type:      msgType,
		Timestamp: at.UnixNano(),
		Cursor:    seq,
		Data:      s.ToJSON(),
	})
}

var gitCommand = func(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (d *Daemon) fillGitState(s *schema.Session) {
	if s.Meta(schema.SessionKeyGitHead) != "" {
		return
	}
	dir := s.WorkingDirectory
	if dir == "" {
		dir = d.cfg.ProjectRoot
	}
	head, err := gitCommand(dir, "rev-parse", "HEAD")
	if err != nil || head == "" {
		return
	}
	if s.Metadata == nil {
		s.Metadata = make(map[string]string)
	}
	s.Metadata[schema.SessionKeyGitHead] = head
	if branch, err := gitCommand(dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && branch != "" {
		s.Metadata[schema.SessionKeyGitBranch] = branch
	}
}

// applyEventToSession keeps a session's model and effort at the latest values its
// own (non-subagent) events report, and records a declared parent.
func applyEventToSession(s *schema.Session, event *schema.Event) {
	set := func(key, v string) {
		if v == "" {
			return
		}
		if s.Metadata == nil {
			s.Metadata = make(map[string]string)
		}
		s.Metadata[key] = v
	}
	if event.AgentID == "" {
		set(schema.SessionKeyModel, event.Model)
		set(schema.SessionKeyEffort, event.Effort)
	}
	if event.ParentSessionID != "" && event.ParentSessionID != event.SessionID && s.Meta(schema.SessionKeyParentSessionID) == "" {
		set(schema.SessionKeyParentSessionID, event.ParentSessionID)
	}
}

// UpdateSessionInfo applies what a tool hook announced about a session: its agent
// context, its first prompt as the title, and lifecycle start or end.
func (d *Daemon) UpdateSessionInfo(info api.SessionInfo) (*schema.Session, error) {
	if info.SessionID == "" {
		return nil, fmt.Errorf("session_id is required")
	}
	d.eventMu.Lock()
	defer d.eventMu.Unlock()

	now := time.Now()
	s, err := d.idx.GetSession(info.SessionID)
	created := false
	if err != nil || s == nil {
		toolName := info.ToolName
		if toolName == "" {
			toolName = "unknown"
		}
		s = &schema.Session{
			SessionID:        info.SessionID,
			ToolName:         toolName,
			Status:           schema.SessionActive,
			StartedAt:        now,
			WorkingDirectory: info.WorkingDirectory,
		}
		created = true
	}
	if s.Metadata == nil {
		s.Metadata = make(map[string]string)
	}
	if s.ToolName == "unknown" && info.ToolName != "" {
		s.ToolName = info.ToolName
	}
	if s.WorkingDirectory == "" && info.WorkingDirectory != "" {
		s.WorkingDirectory = info.WorkingDirectory
	}

	changed := map[string]string{}
	set := func(key, v string, keepExisting bool) {
		if v == "" || s.Metadata[key] == v || (keepExisting && s.Metadata[key] != "") {
			return
		}
		s.Metadata[key] = v
		changed[key] = v
	}
	if info.AgentID == "" {
		set(schema.SessionKeyModel, info.Model, false)
		set(schema.SessionKeyEffort, info.Effort, false)
	}
	set(schema.SessionKeyTitle, schema.ShortTitle(info.Title), true)
	if info.ParentSessionID != info.SessionID {
		set(schema.SessionKeyParentSessionID, info.ParentSessionID, true)
	}

	if info.EditTool != "" {
		d.activity.set(info.SessionID, info.Context, now)
	}

	started := created
	ended := false
	switch info.Lifecycle {
	case "start":
		if s.Status != schema.SessionActive {
			s.Status = schema.SessionActive
			s.EndedAt = time.Time{}
			s.StartedAt = now
			started = true
		}
	case "end":
		if s.Status == schema.SessionActive {
			s.Status = schema.SessionEnded
			s.EndedAt = now
			ended = true
		}
	}
	if started {
		d.fillGitState(s)
		for _, k := range []string{schema.SessionKeyGitBranch, schema.SessionKeyGitHead} {
			if v := s.Metadata[k]; v != "" {
				changed[k] = v
			}
		}
	}

	if err := d.idx.UpsertSession(s); err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		d.appendSessionInfo(s.SessionID, changed)
	}
	if started {
		d.publishSession(index.FeedSessionStart, "session_start", s, s.StartedAt)
	}
	if ended {
		d.publishSession(index.FeedSessionEnd, "session_end", s, s.EndedAt)
	}
	return s, nil
}

// appendSessionInfo writes session metadata to the event log so an index rebuild
// restores titles, models and git state.
func (d *Daemon) appendSessionInfo(sessionID string, values map[string]string) {
	if d.logWriter == nil {
		return
	}
	meta := map[string]string{"event_type": index.SessionInfoEventType}
	for k, v := range values {
		meta[k] = v
	}
	ev := &schema.Event{
		EventID:   schema.NewEventID(),
		Version:   schema.SchemaVersion,
		FilePath:  ".belay/sessions",
		Op:        schema.OpModify,
		SessionID: sessionID,
		Metadata:  meta,
	}
	ev.SetTimestamp(time.Now())
	if err := d.logWriter.Append(ev); err != nil {
		d.logger.Printf("warning: append session info %s: %v", sessionID, err)
	}
}
