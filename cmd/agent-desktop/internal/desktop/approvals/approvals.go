// Package approvals is the pure approval-inbox model: filtering, selection,
// pending counts, modified-argument validation, decision mapping, idempotency
// keys and optimistic removal with rollback. It performs no I/O.
package approvals

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// Decision is the user's answer to one approval.
type Decision string

const (
	Approved         Decision = "approved"
	ModifiedApproved Decision = "modified_approved"
	Rejected         Decision = "rejected"
)

// ErrInvalidDecision reports an unknown decision spelling.
var ErrInvalidDecision = errors.New("approvals: invalid decision")

// ParseDecision accepts the short UI spelling and the proto enum name.
func ParseDecision(s string) (Decision, error) {
	switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "APPROVAL_DECISION_"))) {
	case "approved", "approve":
		return Approved, nil
	case "modified_approved", "modified-approved", "modified", "modify":
		return ModifiedApproved, nil
	case "rejected", "reject", "reject_reason":
		return Rejected, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidDecision, s)
	}
}

// Filter narrows the inbox. Zero fields match everything. Status compares
// normalized approval statuses ("pending", "approved", …).
type Filter struct {
	WorkspaceID string
	SessionID   string
	Status      string
}

// Match reports whether a is in the filter.
func (f Filter) Match(a hubclient.Approval) bool {
	if f.WorkspaceID != "" && a.WorkspaceID != "" && a.WorkspaceID != f.WorkspaceID {
		return false
	}
	if f.SessionID != "" && a.SessionID != f.SessionID {
		return false
	}
	if f.Status != "" && NormalizeStatus(a.Status) != NormalizeStatus(f.Status) {
		return false
	}
	return true
}

// Empty reports whether the filter matches everything.
func (f Filter) Empty() bool {
	return f.WorkspaceID == "" && f.SessionID == "" && f.Status == ""
}

// NormalizeStatus maps "APPROVAL_STATUS_PENDING" and "pending" to "pending".
func NormalizeStatus(s string) string {
	s = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "APPROVAL_STATUS_")
	return strings.ToLower(s)
}

// State is the inbox.
type State struct {
	Items    []hubclient.Approval
	Filter   Filter
	Selected string
	Notice   string
}

// New builds an inbox and selects the first visible item.
func New(items []hubclient.Approval) State {
	s := State{}
	s.SetItems(items)
	return s
}

// SetItems replaces the inbox, keeping the selection when it is still visible
// and otherwise choosing the first visible item.
func (s *State) SetItems(items []hubclient.Approval) {
	s.Items = append([]hubclient.Approval(nil), items...)
	s.ensureSelection()
}

// PendingCount is the number of items in the inbox (the Hub lists only
// pending approvals).
func (s *State) PendingCount() int { return len(s.Items) }

// Visible returns the items matching the filter, in Hub order.
func (s *State) Visible() []hubclient.Approval {
	out := make([]hubclient.Approval, 0, len(s.Items))
	for _, a := range s.Items {
		if s.Filter.Match(a) {
			out = append(out, a)
		}
	}
	return out
}

// VisiblePendingCount is the filtered pending count shown in the badge.
func (s *State) VisiblePendingCount() int { return len(s.Visible()) }

// Index returns the position of id in Items, or -1.
func (s *State) Index(id string) int {
	for i, a := range s.Items {
		if a.ID == id {
			return i
		}
	}
	return -1
}

// Item returns the inbox item with id.
func (s *State) Item(id string) (hubclient.Approval, bool) {
	if i := s.Index(id); i >= 0 {
		return s.Items[i], true
	}
	return hubclient.Approval{}, false
}

// Select chooses id when it is visible. It returns false for an item outside
// the current filter.
func (s *State) Select(id string) bool {
	a, ok := s.Item(id)
	if !ok || !s.Filter.Match(a) {
		return false
	}
	s.Selected = id
	return true
}

// SelectVisible chooses the visible item at index i (in Visible order).
func (s *State) SelectVisible(i int) bool {
	visible := s.Visible()
	if i < 0 || i >= len(visible) {
		return false
	}
	s.Selected = visible[i].ID
	return true
}

// SelectedItem returns the selected visible item.
func (s *State) SelectedItem() (hubclient.Approval, bool) {
	if s.Selected == "" {
		return hubclient.Approval{}, false
	}
	a, ok := s.Item(s.Selected)
	if !ok || !s.Filter.Match(a) {
		return hubclient.Approval{}, false
	}
	return a, true
}

// SetFilter replaces the filter and keeps the selection valid.
func (s *State) SetFilter(f Filter) {
	s.Filter = f
	s.ensureSelection()
}

// ClearFilter resets the filter.
func (s *State) ClearFilter() {
	s.Filter = Filter{}
	s.ensureSelection()
}

func (s *State) ensureSelection() {
	if s.Selected != "" {
		if a, ok := s.Item(s.Selected); ok && s.Filter.Match(a) {
			return
		}
	}
	visible := s.Visible()
	if len(visible) == 0 {
		s.Selected = ""
		return
	}
	s.Selected = visible[0].ID
}

// Removal records an optimistic removal so it can be rolled back.
type Removal struct {
	Item  hubclient.Approval
	Index int
}

// BeginResolve removes id from the inbox optimistically. The caller performs
// the RPC and calls Rollback on failure or Commit on success.
func (s *State) BeginResolve(id string) (Removal, bool) {
	i := s.Index(id)
	if i < 0 {
		return Removal{}, false
	}
	r := Removal{Item: s.Items[i], Index: i}
	s.Items = append(s.Items[:i], s.Items[i+1:]...)
	if s.Selected == id {
		s.Selected = ""
		s.ensureSelection()
	}
	return r, true
}

// Rollback re-inserts an optimistically removed item at its old position.
func (s *State) Rollback(r Removal) {
	if r.Item.ID == "" {
		return
	}
	index := r.Index
	if index < 0 || index > len(s.Items) {
		index = len(s.Items)
	}
	s.Items = append(s.Items, hubclient.Approval{})
	copy(s.Items[index+1:], s.Items[index:])
	s.Items[index] = r.Item
	s.Selected = r.Item.ID
}

// Commit drops a removal (no-op kept for symmetry and readable call sites).
func (s *State) Commit(Removal) {}

// ErrEmptyArguments rejects a blank modified-arguments payload.
var ErrEmptyArguments = errors.New("approvals: modified arguments are required")

// ErrInvalidArguments rejects a payload that is not a JSON object.
var ErrInvalidArguments = errors.New("approvals: modified arguments must be a JSON object")

// MaxModifiedArgumentsBytes bounds the JSON editor payload.
const MaxModifiedArgumentsBytes = 256 << 10

// ValidateModifiedArguments checks that raw is a single JSON object and
// returns its compact form, ready for ResolveApproval.
func ValidateModifiedArguments(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrEmptyArguments
	}
	if len(trimmed) > MaxModifiedArgumentsBytes {
		return "", fmt.Errorf("%w: larger than %d bytes", ErrInvalidArguments, MaxModifiedArgumentsBytes)
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidArguments, err)
	}
	if obj == nil {
		return "", ErrInvalidArguments
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", fmt.Errorf("%w: trailing data", ErrInvalidArguments)
	}
	compact, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidArguments, err)
	}
	return string(compact), nil
}

// IdempotencyKey derives a stable key for one decision. Retrying the same
// request reuses it; changing the modified arguments or note yields a new key
// so the Hub does not replay the old answer.
func IdempotencyKey(approvalID string, decision Decision, modifiedJSON, note string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", approvalID, decision, strings.TrimSpace(modifiedJSON), strings.TrimSpace(note))
	return "desktop-approval-" + hex.EncodeToString(h.Sum(nil))[:24]
}
