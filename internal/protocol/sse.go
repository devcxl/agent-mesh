package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	SSEKindSnapshot  = "snapshot"
	SSEKindDelta     = "delta"
	SSEKindHeartbeat = "heartbeat"
	SSEKindReconnect = "reconnect"
)

var (
	ErrEmptyCursor   = errors.New("protocol: empty SSE cursor")
	ErrInvalidCursor = errors.New("protocol: invalid SSE cursor")
	ErrInvalidSSE    = errors.New("protocol: invalid SSE event")
)

// Cursor is a monotonic SSE stream position encoded as "<seq>:<id>".
type Cursor struct {
	Seq int64
	ID  string
}

// Encode formats Cursor as "<seq>:<id>".
func (c Cursor) Encode() string {
	return strconv.FormatInt(c.Seq, 10) + ":" + sanitizeSSEHeaderLine(c.ID)
}

// IsZero reports whether the cursor is unset.
func (c Cursor) IsZero() bool {
	return c.Seq == 0 && c.ID == ""
}

// Compare orders two cursors monotonically by Seq, then ID.
func (c Cursor) Compare(other Cursor) int {
	if c.Seq < other.Seq {
		return -1
	}
	if c.Seq > other.Seq {
		return 1
	}
	return strings.Compare(c.ID, other.ID)
}

// MarshalText encodes Cursor as "<seq>:<id>".
func (c Cursor) MarshalText() ([]byte, error) {
	if c.Seq < 0 || c.ID == "" || strings.ContainsAny(c.ID, "\r\n") {
		return nil, ErrInvalidCursor
	}
	return []byte(c.Encode()), nil
}

// UnmarshalText decodes "<seq>:<id>" into Cursor.
func (c *Cursor) UnmarshalText(text []byte) error {
	parsed, err := ParseCursor(string(text))
	if err != nil {
		return err
	}
	*c = parsed
	return nil
}

// ParseCursor parses a monotonic cursor formatted as "<seq>:<id>".
func ParseCursor(s string) (Cursor, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return Cursor{}, ErrEmptyCursor
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return Cursor{}, fmt.Errorf("%w: newline in cursor", ErrInvalidCursor)
	}

	seqStr, idStr, ok := strings.Cut(trimmed, ":")
	if !ok || seqStr == "" || idStr == "" {
		return Cursor{}, fmt.Errorf("%w: expected <seq>:<id>, got %q", ErrInvalidCursor, s)
	}
	for i := 0; i < len(seqStr); i++ {
		if seqStr[i] < '0' || seqStr[i] > '9' {
			return Cursor{}, fmt.Errorf("%w: invalid sequence %q", ErrInvalidCursor, seqStr)
		}
	}

	seq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil || seq < 0 {
		return Cursor{}, fmt.Errorf("%w: sequence out of range %q", ErrInvalidCursor, seqStr)
	}

	return Cursor{
		Seq: seq,
		ID:  idStr,
	}, nil
}

// FormatLastEventID formats a Cursor for the HTTP Last-Event-ID header.
func FormatLastEventID(c Cursor) string {
	return c.Encode()
}

// ParseLastEventID parses an HTTP Last-Event-ID header value into a Cursor.
// Returns ErrEmptyCursor when headerVal is blank.
func ParseLastEventID(headerVal string) (Cursor, error) {
	return ParseCursor(headerVal)
}

// SessionTopic returns the canonical SSE topic for a session stream.
func SessionTopic(sessionID string) string {
	return "session/" + sessionID
}

// WorkspaceBoardTopic returns the canonical SSE topic for a workspace Kanban board stream.
func WorkspaceBoardTopic(workspaceID string) string {
	return "workspace/" + workspaceID + "/board"
}

// IsValidSSEKind reports whether kind is one of snapshot, delta, heartbeat, or reconnect.
func IsValidSSEKind(kind string) bool {
	switch kind {
	case SSEKindSnapshot, SSEKindDelta, SSEKindHeartbeat, SSEKindReconnect:
		return true
	default:
		return false
	}
}

// SSEEvent represents a server-sent event envelope with monotonic cursor and JSON payload.
type SSEEvent struct {
	ID        Cursor          `json:"id"`
	Topic     string          `json:"topic"`
	Kind      string          `json:"kind"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Validate checks that SSEEvent has a valid kind, non-empty topic, and valid cursor.
func (e SSEEvent) Validate() error {
	if !IsValidSSEKind(e.Kind) {
		return fmt.Errorf("%w: unsupported kind %q", ErrInvalidSSE, e.Kind)
	}
	if strings.TrimSpace(e.Topic) == "" || strings.ContainsAny(e.Topic, "\r\n") {
		return fmt.Errorf("%w: invalid topic %q", ErrInvalidSSE, e.Topic)
	}
	if e.ID.Seq < 0 || e.ID.ID == "" || strings.ContainsAny(e.ID.ID, "\r\n") {
		return fmt.Errorf("%w: invalid cursor", ErrInvalidSSE)
	}
	return nil
}

// FormatSSE formats the SSEEvent in standard Server-Sent Events wire format.
func (e SSEEvent) FormatSSE() string {
	env := struct {
		ID        string          `json:"id,omitempty"`
		Topic     string          `json:"topic"`
		Kind      string          `json:"kind"`
		Timestamp string          `json:"timestamp,omitempty"`
		Payload   json.RawMessage `json:"payload,omitempty"`
	}{
		Topic: e.Topic,
		Kind:  e.Kind,
	}

	if !e.ID.IsZero() {
		env.ID = e.ID.Encode()
	}
	if !e.Timestamp.IsZero() {
		env.Timestamp = e.Timestamp.UTC().Format(time.RFC3339Nano)
	}
	if trimmedPayload := bytes.TrimSpace(e.Payload); len(trimmedPayload) > 0 {
		if json.Valid(trimmedPayload) {
			env.Payload = trimmedPayload
		} else {
			if rawStr, err := json.Marshal(string(e.Payload)); err == nil {
				env.Payload = rawStr
			}
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(env)
	dataLine := strings.TrimSuffix(buf.String(), "\n")

	var out strings.Builder
	if !e.ID.IsZero() {
		out.WriteString("id: ")
		out.WriteString(e.ID.Encode())
		out.WriteByte('\n')
	}
	if kind := sanitizeSSEHeaderLine(e.Kind); kind != "" {
		out.WriteString("event: ")
		out.WriteString(kind)
		out.WriteByte('\n')
	}
	out.WriteString("data: ")
	out.WriteString(dataLine)
	out.WriteString("\n\n")
	return out.String()
}

func sanitizeSSEHeaderLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	replacer := strings.NewReplacer("\r", "", "\n", "")
	return replacer.Replace(s)
}
