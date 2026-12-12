package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/schema"
)

func indexTestEvents(t *testing.T, f *testFixture, n int) []*schema.Event {
	t.Helper()
	var out []*schema.Event
	base := time.Now().UnixNano()
	for i := 0; i < n; i++ {
		ev := &schema.Event{EventID: schema.NewEventID(), Version: schema.SchemaVersion, FilePath: "f.go", Op: schema.OpModify, TimestampNano: base + int64(i), SessionID: "s1"}
		ev.ApplyContext(schema.Context{Model: "model-x", EditTool: "Edit"}, true)
		ev.LinesAdded, ev.LinesRemoved, ev.HasDiffStats = 3, 1, true
		if err := f.idx.IndexEvent(ev, "", 0); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func runStream(t *testing.T, f *testFixture, url string, header map[string]string, during func()) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", url, nil).WithContext(ctx)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handler.ServeHTTP(rr, req)
	}()
	time.Sleep(50 * time.Millisecond)
	if during != nil {
		during()
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	return rr.Body.String()
}

func TestEvents_SinceCursorPages(t *testing.T) {
	f := newTestFixture(t)
	evs := indexTestEvents(t, f, 3)

	rr := httptest.NewRecorder()
	f.handler.ServeHTTP(rr, httptest.NewRequest("GET", "/api/events?since=0&limit=2", nil))
	var page struct {
		Events     []schema.Event `json:"events"`
		NextCursor int64          `json:"next_cursor"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 2 || page.Events[0].EventID != evs[0].EventID || page.Events[0].Model != "model-x" || page.Events[0].LinesAdded != 3 {
		t.Fatalf("first page wrong: %s", rr.Body.String())
	}

	rr = httptest.NewRecorder()
	f.handler.ServeHTTP(rr, httptest.NewRequest("GET", "/api/events?since="+itoa(page.NextCursor), nil))
	page.Events = nil
	_ = json.Unmarshal(rr.Body.Bytes(), &page)
	if len(page.Events) != 1 || page.Events[0].EventID != evs[2].EventID {
		t.Fatalf("second page wrong: %s", rr.Body.String())
	}
}

func TestStream_ReplaysFromCursorThenGoesLive(t *testing.T) {
	f := newTestFixture(t)
	evs := indexTestEvents(t, f, 3)
	first, _ := f.idx.CursorFor(index.FeedEvent, evs[0].EventID)
	sess := &schema.Session{SessionID: "s1", ToolName: "agent", Status: schema.SessionActive, StartedAt: time.Now()}
	if err := f.idx.UpsertSession(sess); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.idx.AddFeed(index.FeedSessionStart, "s1@1", 1); err != nil {
		t.Fatal(err)
	}

	body := runStream(t, f, "/api/stream?since="+itoa(first), nil, func() {
		f.server.Broadcast(&EventMessage{Type: "file_event", Cursor: first + 1, Data: "stale"})
		f.server.Broadcast(&EventMessage{Type: "file_event", Cursor: 999, Data: "live"})
	})

	if strings.Contains(body, evs[0].EventID) {
		t.Fatal("the event at the resume cursor itself must not be repeated")
	}
	for _, ev := range evs[1:] {
		if !strings.Contains(body, ev.EventID) {
			t.Fatalf("replay missing %s:\n%s", ev.EventID, body)
		}
	}
	if !strings.Contains(body, `"type":"session_start"`) || !strings.Contains(body, "id: 999") || strings.Contains(body, `"stale"`) {
		t.Fatalf("expected session_start, the live event, and no repeat of a replayed cursor:\n%s", body)
	}
}

func TestStream_LastEventIDResumes(t *testing.T) {
	f := newTestFixture(t)
	evs := indexTestEvents(t, f, 2)
	c, _ := f.idx.CursorFor(index.FeedEvent, evs[0].EventID)
	body := runStream(t, f, "/api/stream", map[string]string{"Last-Event-ID": itoa(c)}, nil)
	if strings.Contains(body, evs[0].EventID) || !strings.Contains(body, evs[1].EventID) {
		t.Fatalf("Last-Event-ID should resume after its cursor:\n%s", body)
	}
}

func TestStream_WithoutCursorStartsLive(t *testing.T) {
	f := newTestFixture(t)
	evs := indexTestEvents(t, f, 1)
	body := runStream(t, f, "/api/stream", nil, nil)
	if strings.Contains(body, evs[0].EventID) {
		t.Fatalf("a plain connect must not replay history:\n%s", body)
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}
