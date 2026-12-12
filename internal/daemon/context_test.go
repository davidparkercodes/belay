package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/davidparkercodes/belay/internal/api"
	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/schema"
	"github.com/davidparkercodes/belay/internal/store"
)

func stubGit(t *testing.T, branch, head string) {
	t.Helper()
	orig := gitCommand
	gitCommand = func(dir string, args ...string) (string, error) {
		if len(args) == 3 && args[1] == "--abbrev-ref" {
			return branch, nil
		}
		return head, nil
	}
	t.Cleanup(func() { gitCommand = orig })
}

func onlyEvent(t *testing.T, d *Daemon, file string) *schema.Event {
	t.Helper()
	events, err := d.idx.QueryEvents(&index.Query{FilePaths: []string{file}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("want 1 event for %s, got %d", file, len(events))
	}
	return events[0]
}

func TestContext_HookContextEnrichesWatcherDuplicate(t *testing.T) {
	stubGit(t, "main", "abc123")
	d := testDaemonWithSubsystems(t)
	now := time.Now()

	watcher := hookEvent("uuid-1", "a.go", "hash-1", now)
	watcher.Attribution = schema.AttrPID
	watcher.Metadata = nil
	d.processEvent(watcher)

	hook := hookEvent("uuid-1", "a.go", "hash-1", now.Add(200*time.Millisecond))
	hook.ApplyContext(schema.Context{Model: "model-a", Effort: "high", AgentID: "agent-7", AgentType: "explorer", ParentSessionID: "uuid-1", EditTool: "Edit"}, true)
	d.processEvent(hook)

	ev := onlyEvent(t, d, "a.go")
	if ev.Model != "model-a" || ev.Effort != "high" || ev.AgentID != "agent-7" || ev.EditTool != "Edit" || ev.ParentSessionID != "uuid-1" {
		t.Fatalf("duplicate hook report should enrich the stored event, got %+v", ev)
	}
	if ev.Cursor == 0 {
		t.Fatal("indexed event should carry a cursor")
	}
	if ev.EventID != watcher.EventID {
		t.Fatal("enrichment must keep the original event id")
	}
}

func TestContext_BashRunTagsUnhookedWrites(t *testing.T) {
	stubGit(t, "main", "abc123")
	d := testDaemonWithSubsystems(t)
	now := time.Now()

	cp := &schema.Event{
		EventID:     schema.NewEventID(),
		Version:     schema.SchemaVersion,
		Op:          schema.OpCheckpoint,
		SessionID:   "uuid-2",
		Attribution: schema.AttrManual,
		Metadata:    map[string]string{"label": "pre-bash: make"},
	}
	cp.ApplyContext(schema.Context{Model: "model-b", Effort: "low", EditTool: "Bash"}, true)
	cp.SetTimestamp(now)
	d.processEvent(cp)

	w := hookEvent("uuid-2", "out.txt", "hash-2", now.Add(time.Second))
	w.Attribution = schema.AttrPID
	w.Metadata = nil
	d.processEvent(w)

	ev := onlyEvent(t, d, "out.txt")
	if ev.EditTool != "Bash" || ev.Model != "model-b" || ev.Effort != "low" {
		t.Fatalf("write during a shell run should borrow its context, got tool=%q model=%q effort=%q", ev.EditTool, ev.Model, ev.Effort)
	}

	s, err := d.idx.GetSession("uuid-2")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if s.Meta(schema.SessionKeyModel) != "model-b" || s.Meta(schema.SessionKeyGitHead) != "abc123" || s.Meta(schema.SessionKeyGitBranch) != "main" {
		t.Fatalf("session should carry model and git state, got %v", s.Metadata)
	}
}

func TestContext_SubagentModelDoesNotReplaceSessionModel(t *testing.T) {
	stubGit(t, "", "")
	d := testDaemonWithSubsystems(t)
	now := time.Now()

	main := hookEvent("uuid-3", "m.go", "h1", now)
	main.Model = "model-main"
	d.processEvent(main)
	sub := hookEvent("uuid-3", "s.go", "h2", now.Add(time.Second))
	sub.ApplyContext(schema.Context{Model: "model-sub", AgentID: "ag-1", ParentSessionID: "uuid-3"}, true)
	d.processEvent(sub)

	s, _ := d.idx.GetSession("uuid-3")
	if got := s.Meta(schema.SessionKeyModel); got != "model-main" {
		t.Fatalf("session model should stay the main agent's, got %q", got)
	}
	agents, err := d.idx.SessionAgents("uuid-3")
	if err != nil || len(agents) != 1 || agents[0].AgentID != "ag-1" || agents[0].Model != "model-sub" {
		t.Fatalf("subagent should be listed under its session, got %+v (%v)", agents, err)
	}
}

func TestContext_DiffStats(t *testing.T) {
	stubGit(t, "", "")
	d := testDaemonWithSubsystems(t)
	objStore, err := store.NewStore(filepath.Join(t.TempDir(), "objects"), false)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { objStore.Close() })
	d.objStore = objStore

	h1, _, _ := objStore.Put([]byte("a\nb\n"))
	h2, _, _ := objStore.Put([]byte("a\nB\nc\n"))
	now := time.Now()

	first := hookEvent("uuid-4", "f.txt", h1, now)
	first.Op = schema.OpCreate
	d.processEvent(first)
	d.processEvent(hookEvent("uuid-4", "f.txt", h2, now.Add(time.Second)))
	del := hookEvent("uuid-4", "f.txt", "", now.Add(2*time.Second))
	del.Op = schema.OpDelete
	d.processEvent(del)

	events, _ := d.idx.QueryEvents(&index.Query{FilePaths: []string{"f.txt"}})
	if len(events) != 3 {
		t.Fatalf("want 3 events, got %d", len(events))
	}
	want := [][2]int{{2, 0}, {2, 1}, {0, 3}}
	h3, _, _ := objStore.Put([]byte("a\nB\nc\nd\n"))
	recreate := hookEvent("uuid-4", "g.txt", h2, now)
	recreate.Op = schema.OpCreate
	d.processEvent(recreate)
	rename := hookEvent("uuid-4b", "g.txt", h3, now.Add(time.Second))
	rename.Op = schema.OpCreate
	d.processEvent(rename)
	if g, _ := d.idx.LatestEvent("g.txt"); g == nil || g.LinesAdded != 1 || g.LinesRemoved != 0 {
		t.Fatalf("a create over a tracked file should count against its last content, got %+v", g)
	}
	for i, ev := range events {
		if !ev.HasDiffStats || ev.LinesAdded != want[i][0] || ev.LinesRemoved != want[i][1] {
			t.Fatalf("event %d (%s): got +%d -%d (has=%v), want +%d -%d", i, ev.Op, ev.LinesAdded, ev.LinesRemoved, ev.HasDiffStats, want[i][0], want[i][1])
		}
	}
}

func TestUpdateSessionInfo_TitleLifecycleAndFeed(t *testing.T) {
	stubGit(t, "feature/x", "deadbeef")
	d := testDaemonWithSubsystems(t)

	if _, err := d.UpdateSessionInfo(api.SessionInfo{SessionID: "uuid-5", ToolName: "agent-cli", Lifecycle: "start"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := d.UpdateSessionInfo(api.SessionInfo{SessionID: "uuid-5", Title: "  Build the   three-way <b>match</b> report  "}); err != nil {
		t.Fatalf("title: %v", err)
	}
	if _, err := d.UpdateSessionInfo(api.SessionInfo{SessionID: "uuid-5", Title: "a later prompt", Context: schema.Context{Model: "vendor-opus-9", Effort: "high"}}); err != nil {
		t.Fatalf("second title: %v", err)
	}
	s, err := d.UpdateSessionInfo(api.SessionInfo{SessionID: "uuid-5", Lifecycle: "end"})
	if err != nil {
		t.Fatalf("end: %v", err)
	}

	j := s.ToJSON()
	if j.Title != "Build the three-way match report" {
		t.Fatalf("first prompt should become the title, got %q", j.Title)
	}
	if j.DisplayName != "Opus, high, Build the three-way match report" {
		t.Fatalf("display name = %q", j.DisplayName)
	}
	if j.GitBranch != "feature/x" || j.GitHead != "deadbeef" || j.Status != "ended" {
		t.Fatalf("unexpected session %+v", j)
	}

	entries, err := d.idx.FeedAfter(0, 0)
	if err != nil {
		t.Fatalf("feed: %v", err)
	}
	var kinds []string
	for _, e := range entries {
		kinds = append(kinds, e.Kind)
	}
	if len(kinds) != 2 || kinds[0] != index.FeedSessionStart || kinds[1] != index.FeedSessionEnd {
		t.Fatalf("feed should hold start then end, got %v", kinds)
	}
}
