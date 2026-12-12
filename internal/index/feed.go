package index

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/davidparkercodes/belay/internal/schema"
)

// Feed kinds. Every indexed event and every session start and end gets one feed
// row; its seq is the cursor consumers resume from.
const (
	FeedEvent        = "event"
	FeedSessionStart = "session_start"
	FeedSessionEnd   = "session_end"
)

const metaFeedBackfilled = "feed_backfilled"

const eventColumns = `events.event_id, events.timestamp_nano, events.file_path, events.operation,
			events.content_hash, events.previous_hash, events.content_size, events.old_path,
			events.session_id, events.attribution_method, events.attribution_confidence,
			events.is_conflict, events.metadata,
			events.model, events.effort, events.agent_id, events.agent_type, events.parent_session_id,
			events.edit_tool, events.lines_added, events.lines_removed, events.has_diff_stats,
			COALESCE(feed.seq, 0)`

const eventFrom = `FROM events LEFT JOIN feed ON feed.kind = 'event' AND feed.ref = events.event_id`

const eventInsertSQL = `
		INSERT OR REPLACE INTO events (
			event_id, timestamp_nano, file_path, operation,
			content_hash, previous_hash, content_size, old_path,
			session_id, attribution_method, attribution_confidence,
			is_conflict, segment_file, segment_offset, metadata,
			model, effort, agent_id, agent_type, parent_session_id,
			edit_tool, lines_added, lines_removed, has_diff_stats
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const feedInsertSQL = `INSERT OR IGNORE INTO feed (kind, ref, ts) VALUES (?, ?, ?)`

var eventContextColumns = []struct{ name, ddl string }{
	{"model", "TEXT DEFAULT ''"},
	{"effort", "TEXT DEFAULT ''"},
	{"agent_id", "TEXT DEFAULT ''"},
	{"agent_type", "TEXT DEFAULT ''"},
	{"parent_session_id", "TEXT DEFAULT ''"},
	{"edit_tool", "TEXT DEFAULT ''"},
	{"lines_added", "INTEGER DEFAULT 0"},
	{"lines_removed", "INTEGER DEFAULT 0"},
	{"has_diff_stats", "INTEGER DEFAULT 0"},
}

func eventArgs(e *schema.Event, segmentFile string, segmentOffset int64, metadataJSON string) []interface{} {
	return []interface{}{
		e.EventID, e.TimestampNano, e.FilePath, e.Op.String(),
		e.ContentHash, e.PreviousHash, e.ContentSize, e.OldPath,
		e.SessionID, int(e.Attribution), e.AttributionConfidence,
		boolToInt(e.IsConflict), segmentFile, segmentOffset, metadataJSON,
		e.Model, e.Effort, e.AgentID, e.AgentType, e.ParentSessionID,
		e.EditTool, e.LinesAdded, e.LinesRemoved, boolToInt(e.HasDiffStats),
	}
}

func (idx *Index) migrateEventColumns() error {
	rows, err := idx.db.Query("PRAGMA table_info(events)")
	if err != nil {
		return fmt.Errorf("read events columns: %w", err)
	}
	have := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan events columns: %w", err)
		}
		have[name] = true
	}
	rows.Close()
	for _, c := range eventContextColumns {
		if have[c.name] {
			continue
		}
		if _, err := idx.db.Exec("ALTER TABLE events ADD COLUMN " + c.name + " " + c.ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("add events.%s: %w", c.name, err)
		}
	}
	return nil
}

// backfillFeed gives events indexed before the feed existed a cursor, in time order, once.
func (idx *Index) backfillFeed() error {
	done, err := idx.GetMeta(metaFeedBackfilled)
	if err != nil {
		return err
	}
	if done != "" {
		return nil
	}
	if _, err := idx.db.Exec(`INSERT OR IGNORE INTO feed (kind, ref, ts)
		SELECT 'event', event_id, timestamp_nano FROM events ORDER BY timestamp_nano, event_id`); err != nil {
		return fmt.Errorf("backfill feed: %w", err)
	}
	return idx.SetMeta(metaFeedBackfilled, "1")
}

// AddFeed records a feed entry once per (kind, ref). It returns the entry's cursor
// and whether this call created it.
func (idx *Index) AddFeed(kind, ref string, ts int64) (int64, bool, error) {
	res, err := idx.db.Exec(feedInsertSQL, kind, ref, ts)
	if err != nil {
		return 0, false, fmt.Errorf("add feed %s %s: %w", kind, ref, err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		seq, err := res.LastInsertId()
		return seq, err == nil, err
	}
	seq, err := idx.CursorFor(kind, ref)
	return seq, false, err
}

// CursorFor returns the cursor of a feed entry, or 0 when it has none.
func (idx *Index) CursorFor(kind, ref string) (int64, error) {
	var seq int64
	err := idx.db.QueryRow("SELECT seq FROM feed WHERE kind = ? AND ref = ?", kind, ref).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cursor for %s %s: %w", kind, ref, err)
	}
	return seq, nil
}

// LatestCursor returns the highest cursor handed out so far.
func (idx *Index) LatestCursor() (int64, error) {
	var seq sql.NullInt64
	if err := idx.db.QueryRow("SELECT MAX(seq) FROM feed").Scan(&seq); err != nil {
		return 0, fmt.Errorf("latest cursor: %w", err)
	}
	return seq.Int64, nil
}

// FeedEntry is one row of the change feed.
type FeedEntry struct {
	Seq  int64
	Kind string
	Ref  string
	TS   int64
}

// FeedAfter returns up to limit feed entries with a cursor greater than after, oldest first.
func (idx *Index) FeedAfter(after int64, limit int) ([]FeedEntry, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := idx.db.Query("SELECT seq, kind, ref, ts FROM feed WHERE seq > ? ORDER BY seq ASC LIMIT ?", after, limit)
	if err != nil {
		return nil, fmt.Errorf("feed after %d: %w", after, err)
	}
	defer rows.Close()
	var out []FeedEntry
	for rows.Next() {
		var f FeedEntry
		if err := rows.Scan(&f.Seq, &f.Kind, &f.Ref, &f.TS); err != nil {
			return nil, fmt.Errorf("scan feed: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SessionAgent summarizes one subagent that wrote events under a session.
type SessionAgent struct {
	AgentID    string `json:"agent_id"`
	AgentType  string `json:"agent_type,omitempty"`
	Model      string `json:"model,omitempty"`
	EventCount int    `json:"event_count"`
}

// SessionAgents returns one row per subagent that recorded events under the session
// (or any session linked to it).
func (idx *Index) SessionAgents(sessionID string) ([]SessionAgent, error) {
	ids := idx.ExpandSessions([]string{sessionID})
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]interface{}, 0, len(ids)*2)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	in := strings.Join(placeholders, ",")
	rows, err := idx.db.Query(`
		SELECT agent_id, MAX(agent_type), MAX(model), COUNT(*)
		FROM events
		WHERE agent_id != '' AND (session_id IN (`+in+`) OR parent_session_id IN (`+in+`))
		GROUP BY agent_id
		ORDER BY MIN(timestamp_nano)`, args...)
	if err != nil {
		return nil, fmt.Errorf("session agents %s: %w", sessionID, err)
	}
	defer rows.Close()
	var out []SessionAgent
	for rows.Next() {
		var a SessionAgent
		if err := rows.Scan(&a.AgentID, &a.AgentType, &a.Model, &a.EventCount); err != nil {
			return nil, fmt.Errorf("scan session agent: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ChildSessions returns sessions whose metadata names sessionID as their parent.
func (idx *Index) ChildSessions(sessionID string) ([]string, error) {
	rows, err := idx.db.Query(`SELECT session_id FROM sessions WHERE json_extract(metadata, '$.parent_session_id') = ? ORDER BY started_at`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("child sessions %s: %w", sessionID, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
