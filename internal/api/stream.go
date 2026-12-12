package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/davidparkercodes/belay/internal/index"
	"github.com/davidparkercodes/belay/internal/schema"
)

const (
	streamBuffer      = 256
	streamReplayBatch = 500
	streamKeepalive   = 25 * time.Second
)

type subscriber struct {
	ch     chan *EventMessage
	lagged atomic.Bool
}

// FileEventData is the payload of file_event, git_event and event_updated stream
// messages: the full event, plus the short op and size keys earlier clients read.
type FileEventData struct {
	schema.EventJSON
	Op   string `json:"op"`
	Size int64  `json:"size"`
}

// NewFileEventData wraps an event for a stream message.
func NewFileEventData(e *schema.Event) FileEventData {
	return FileEventData{EventJSON: e.ToJSON(), Op: e.Op.String(), Size: e.ContentSize}
}

// streamStart reads the resume point: ?since=<cursor> or an SSE Last-Event-ID.
func streamStart(r *http.Request) (int64, bool) {
	if c, ok := parseCursor(r.URL.Query().Get("since")); ok {
		return c, true
	}
	if c, ok := parseCursor(strings.TrimSpace(r.Header.Get("Last-Event-ID"))); ok {
		return c, true
	}
	return 0, false
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	id := fmt.Sprintf("sub-%d", time.Now().UnixNano())
	sub := &subscriber{ch: make(chan *EventMessage, streamBuffer)}

	s.subscribersMu.Lock()
	s.subscribers[id] = sub
	s.subscribersMu.Unlock()

	defer func() {
		s.subscribersMu.Lock()
		delete(s.subscribers, id)
		s.subscribersMu.Unlock()
	}()

	latest, _ := s.idx.LatestCursor()
	last, replay := streamStart(r)
	if !replay {
		last = latest
	}

	hello, _ := json.Marshal(map[string]interface{}{"type": "connected", "id": id, "cursor": latest})
	fmt.Fprintf(w, "data: %s\n\n", hello)
	flusher.Flush()

	ctx := r.Context()
	send := func(msg *EventMessage) bool {
		data, err := json.Marshal(msg)
		if err != nil {
			return true
		}
		if msg.Cursor > 0 {
			if _, err := fmt.Fprintf(w, "id: %d\n", msg.Cursor); err != nil {
				return false
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	catchUp := func() bool {
		for ctx.Err() == nil {
			entries, err := s.idx.FeedAfter(last, streamReplayBatch)
			if err != nil {
				s.logger.Printf("stream replay after %d: %v", last, err)
				return true
			}
			for _, e := range entries {
				if msg := s.feedMessage(e); msg != nil && !send(msg) {
					return false
				}
				last = e.Seq
			}
			if len(entries) < streamReplayBatch {
				return true
			}
		}
		return false
	}

	if replay && !catchUp() {
		return
	}

	keepalive := time.NewTicker(streamKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case msg := <-sub.ch:
			if sub.lagged.Swap(false) {
				if !catchUp() {
					return
				}
			}
			if msg.Cursor > 0 {
				if msg.Cursor <= last {
					continue
				}
				last = msg.Cursor
			}
			if !send(msg) {
				return
			}
		}
	}
}

// feedMessage rebuilds the stream message for a stored feed entry.
func (s *Server) feedMessage(e index.FeedEntry) *EventMessage {
	switch e.Kind {
	case index.FeedEvent:
		ev, err := s.idx.GetEvent(e.Ref)
		if err != nil {
			return nil
		}
		ev.Cursor = e.Seq
		msgType := "file_event"
		if ev.Attribution == schema.AttrGit {
			msgType = "git_event"
		}
		return &EventMessage{Type: msgType, Timestamp: ev.TimestampNano, Cursor: e.Seq, Data: NewFileEventData(ev)}
	case index.FeedSessionStart, index.FeedSessionEnd:
		sid := e.Ref
		if i := strings.LastIndex(sid, "@"); i > 0 {
			sid = sid[:i]
		}
		sess, err := s.idx.GetSession(sid)
		if err != nil {
			return nil
		}
		return &EventMessage{Type: e.Kind, Timestamp: e.TS, Cursor: e.Seq, Data: sess.ToJSON()}
	}
	return nil
}
