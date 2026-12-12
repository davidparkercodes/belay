package schema

import (
	"regexp"
	"strings"
	"time"
)

// Session metadata keys for the agent context and repository state of a session.
const (
	SessionKeyModel           = "model"
	SessionKeyEffort          = "effort"
	SessionKeyTitle           = "title"
	SessionKeyParentSessionID = "parent_session_id"
	SessionKeyAgentID         = "agent_id"
	SessionKeyAgentType       = "agent_type"
	SessionKeyGitBranch       = "git_branch"
	SessionKeyGitHead         = "git_head"
)

// TitleMaxLen is the longest session title kept, in characters.
const TitleMaxLen = 72

// SessionStatus represents the lifecycle state of an AI tool session.
type SessionStatus uint8

const (
	// SessionActive indicates the session is currently running.
	SessionActive SessionStatus = iota + 1
	// SessionEnded indicates the session terminated normally.
	SessionEnded
	// SessionCrashed indicates the session disappeared without a clean shutdown.
	SessionCrashed
)

// String returns the lowercase name of the SessionStatus.
func (s SessionStatus) String() string {
	switch s {
	case SessionActive:
		return "active"
	case SessionEnded:
		return "ended"
	case SessionCrashed:
		return "crashed"
	default:
		return "unknown"
	}
}

// Session represents an AI tool session tracked by Belay.
type Session struct {
	SessionID string `json:"session_id"`

	ToolName string `json:"tool_name"`

	PID int `json:"pid"`

	WorkingDirectory string `json:"working_directory,omitempty"`

	Status SessionStatus `json:"status"`

	StartedAt time.Time `json:"started_at"`

	EndedAt time.Time `json:"ended_at,omitempty"`

	Label string `json:"label,omitempty"`

	Metadata map[string]string `json:"metadata,omitempty"`

	FilesChanged int `json:"files_changed"`
	EventCount   int `json:"event_count"`
}

// Duration returns how long the session has been running, or its total runtime if ended.
func (s *Session) Duration() time.Duration {
	if s.EndedAt.IsZero() {
		return time.Since(s.StartedAt)
	}
	return s.EndedAt.Sub(s.StartedAt)
}

// SessionJSON is the JSON-serializable representation of a Session for API responses.
type SessionJSON struct {
	SessionID    string            `json:"session_id"`
	ToolName     string            `json:"tool_name"`
	PID          int               `json:"pid"`
	Status       string            `json:"status"`
	StartedAt    string            `json:"started_at"`
	EndedAt      string            `json:"ended_at,omitempty"`
	Duration     string            `json:"duration"`
	Label        string            `json:"label,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	FilesChanged int               `json:"files_changed"`
	EventCount   int               `json:"event_count"`

	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	Title           string `json:"title,omitempty"`
	DisplayName     string `json:"display_name"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
	AgentType       string `json:"agent_type,omitempty"`
	GitBranch       string `json:"git_branch,omitempty"`
	GitHead         string `json:"git_head,omitempty"`
}

// ToJSON converts the Session to its JSON-friendly representation.
func (s *Session) ToJSON() SessionJSON {
	j := SessionJSON{
		SessionID:    s.SessionID,
		ToolName:     s.ToolName,
		PID:          s.PID,
		Status:       s.Status.String(),
		StartedAt:    s.StartedAt.Format(time.RFC3339),
		Duration:     s.Duration().Round(time.Second).String(),
		Label:        s.Label,
		Metadata:     s.Metadata,
		FilesChanged: s.FilesChanged,
		EventCount:   s.EventCount,

		Model:           s.Meta(SessionKeyModel),
		Effort:          s.Meta(SessionKeyEffort),
		Title:           s.Meta(SessionKeyTitle),
		ParentSessionID: s.Meta(SessionKeyParentSessionID),
		AgentID:         s.Meta(SessionKeyAgentID),
		AgentType:       s.Meta(SessionKeyAgentType),
		GitBranch:       s.Meta(SessionKeyGitBranch),
		GitHead:         s.Meta(SessionKeyGitHead),
	}
	j.DisplayName = s.DisplayName()
	if !s.EndedAt.IsZero() {
		j.EndedAt = s.EndedAt.Format(time.RFC3339)
	}
	return j
}

// Meta returns one metadata value, or "" when unset.
func (s *Session) Meta(key string) string {
	if s.Metadata == nil {
		return ""
	}
	return s.Metadata[key]
}

// DisplayName reads like "Opus, high, Fix the login redirect": model, effort and
// title when known, falling back to the label and then the session id.
func (s *Session) DisplayName() string {
	var parts []string
	if m := ModelLabel(s.Meta(SessionKeyModel)); m != "" {
		parts = append(parts, m)
	}
	if e := s.Meta(SessionKeyEffort); e != "" {
		parts = append(parts, e)
	}
	title := s.Meta(SessionKeyTitle)
	if s.Label != "" {
		title = s.Label
	}
	if title != "" {
		parts = append(parts, title)
	}
	if len(parts) == 0 || title == "" {
		parts = append(parts, s.SessionID)
	}
	return strings.Join(parts, ", ")
}

var modelFamilies = []string{"opus", "sonnet", "haiku", "fable", "gpt", "gemini", "o1", "o3", "o4", "grok", "llama", "mistral", "qwen", "deepseek"}

var modelDateSuffix = regexp.MustCompile(`[-@]\d{8}$`)

// ModelLabel turns a model id into a short human label: a known family name
// ("claude-opus-4-1" reads "Opus"), otherwise the id without a trailing date.
func ModelLabel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return ""
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	m = modelDateSuffix.ReplaceAllString(m, "")
	for _, tok := range strings.FieldsFunc(strings.ToLower(m), func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == ' ' || r == ':' }) {
		for _, fam := range modelFamilies {
			if tok == fam {
				if len(fam) <= 3 {
					return strings.ToUpper(fam)
				}
				return strings.ToUpper(fam[:1]) + fam[1:]
			}
		}
	}
	return m
}

var titleTags = regexp.MustCompile(`<[^>]*>`)

// ShortTitle turns a prompt into a one-line session title: markup tags dropped,
// whitespace collapsed, cut at a word boundary within TitleMaxLen characters.
func ShortTitle(prompt string) string {
	t := strings.Join(strings.Fields(titleTags.ReplaceAllString(prompt, " ")), " ")
	r := []rune(t)
	if len(r) <= TitleMaxLen {
		return t
	}
	cut := string(r[:TitleMaxLen])
	if i := strings.LastIndex(cut, " "); i > TitleMaxLen/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:-")
}
