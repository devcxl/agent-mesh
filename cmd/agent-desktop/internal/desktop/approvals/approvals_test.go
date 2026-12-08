package approvals

import (
	"errors"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func sampleItems() []hubclient.Approval {
	return []hubclient.Approval{
		{ID: "a1", WorkspaceID: "ws-1", SessionID: "s1", ToolName: "git push", Status: "APPROVAL_STATUS_PENDING"},
		{ID: "a2", WorkspaceID: "ws-1", SessionID: "s2", ToolName: "rm -rf", Status: "APPROVAL_STATUS_PENDING"},
		{ID: "a3", WorkspaceID: "ws-2", SessionID: "s2", ToolName: "deploy", Status: "APPROVAL_STATUS_APPROVED"},
	}
}

func TestFilterAndVisibleCount(t *testing.T) {
	inbox := New(sampleItems())
	if inbox.PendingCount() != 3 || inbox.VisiblePendingCount() != 3 {
		t.Fatalf("pending = %d visible = %d", inbox.PendingCount(), inbox.VisiblePendingCount())
	}
	inbox.SetFilter(Filter{SessionID: "s1"})
	if got := inbox.Visible(); len(got) != 1 || got[0].ID != "a1" {
		t.Fatalf("visible = %+v", got)
	}
	inbox.SetFilter(Filter{WorkspaceID: "ws-1"})
	if got := inbox.Visible(); len(got) != 2 {
		t.Fatalf("workspace filter = %+v", got)
	}
	inbox.SetFilter(Filter{Status: "approved"})
	if got := inbox.Visible(); len(got) != 1 || got[0].ID != "a3" {
		t.Fatalf("status filter = %+v", got)
	}
	inbox.ClearFilter()
	if inbox.Selected == "" {
		t.Fatal("selection should remain after clearing the filter")
	}
}

func TestSelectionFollowsFilterAndItems(t *testing.T) {
	inbox := New(sampleItems())
	if !inbox.Select("a2") {
		t.Fatal("a2 should be selectable")
	}
	inbox.SetFilter(Filter{SessionID: "s1"})
	if inbox.Selected != "a1" {
		t.Fatalf("filter should reselect first visible, got %q", inbox.Selected)
	}
	inbox.SetItems([]hubclient.Approval{{ID: "a9", SessionID: "s1", Status: "APPROVAL_STATUS_PENDING"}})
	if inbox.Selected != "a9" {
		t.Fatalf("selection after refresh = %q", inbox.Selected)
	}
	if inbox.Select("missing") {
		t.Fatal("unknown id must not select")
	}
}

func TestOptimisticRemovalAndRollback(t *testing.T) {
	inbox := New(sampleItems())
	inbox.Select("a2")
	removal, ok := inbox.BeginResolve("a2")
	if !ok {
		t.Fatal("a2 should be removable")
	}
	if inbox.Index("a2") != -1 || inbox.PendingCount() != 2 {
		t.Fatalf("optimistic removal failed: %+v", inbox.Items)
	}
	if inbox.Selected == "a2" {
		t.Fatal("selection should move after removal")
	}
	inbox.Rollback(removal)
	if inbox.Index("a2") != 1 || inbox.PendingCount() != 3 {
		t.Fatalf("rollback failed: %+v", inbox.Items)
	}
	if inbox.Selected != "a2" {
		t.Fatalf("rollback should reselect, got %q", inbox.Selected)
	}
}

func TestValidateModifiedArguments(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr error
	}{
		{name: "object", in: ` {"b": 2, "a": [1]} `},
		{name: "empty object", in: `{}`},
		{name: "empty", in: "   ", wantErr: ErrEmptyArguments},
		{name: "array", in: `[1,2]`, wantErr: ErrInvalidArguments},
		{name: "scalar", in: `42`, wantErr: ErrInvalidArguments},
		{name: "null", in: `null`, wantErr: ErrInvalidArguments},
		{name: "invalid", in: `{"a":}`, wantErr: ErrInvalidArguments},
		{name: "trailing", in: `{} {}`, wantErr: ErrInvalidArguments},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateModifiedArguments(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.HasPrefix(got, "{") {
				t.Fatalf("compacted = %q", got)
			}
		})
	}
}

func TestParseDecision(t *testing.T) {
	for raw, want := range map[string]Decision{
		"approved":                            Approved,
		"APPROVAL_DECISION_APPROVED":          Approved,
		"modified_approved":                   ModifiedApproved,
		"APPROVAL_DECISION_MODIFIED_APPROVED": ModifiedApproved,
		"reject":                              Rejected,
		"APPROVAL_DECISION_REJECTED":          Rejected,
	} {
		got, err := ParseDecision(raw)
		if err != nil || got != want {
			t.Fatalf("%s: got %q err %v", raw, got, err)
		}
	}
	if _, err := ParseDecision("maybe"); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("err = %v", err)
	}
}

func TestIdempotencyKeyStablePerRequest(t *testing.T) {
	a := IdempotencyKey("a1", Approved, "", "")
	b := IdempotencyKey("a1", Approved, "", "")
	if a != b {
		t.Fatalf("keys differ: %q %q", a, b)
	}
	if a == IdempotencyKey("a1", ModifiedApproved, `{"x":1}`, "") {
		t.Fatal("different decisions must yield different keys")
	}
	if a == IdempotencyKey("a2", Approved, "", "") {
		t.Fatal("different approvals must yield different keys")
	}
}
