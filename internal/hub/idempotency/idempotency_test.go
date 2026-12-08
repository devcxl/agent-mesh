package idempotency_test

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

func TestHashRequestIsDeterministicAndOperationScoped(t *testing.T) {
	msg := &hubv1.ResolveApprovalRequest{
		WorkspaceId:  uuid.NewString(),
		ApprovalId:   uuid.NewString(),
		Decision:     hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
		DecisionNote: "ok",
	}

	first, err := idempotency.HashRequest("approval.ResolveApproval", msg)
	if err != nil {
		t.Fatalf("HashRequest: %v", err)
	}
	// Map ordering and repeated marshaling must not perturb the fingerprint.
	for i := 0; i < 5; i++ {
		again, err := idempotency.HashRequest("approval.ResolveApproval", msg)
		if err != nil {
			t.Fatalf("HashRequest #%d: %v", i, err)
		}
		if again != first {
			t.Fatalf("hash changed across calls: %q != %q", again, first)
		}
	}

	otherOp, err := idempotency.HashRequest("approval.CreateApprovalBatch", msg)
	if err != nil {
		t.Fatalf("HashRequest other op: %v", err)
	}
	if otherOp == first {
		t.Fatal("different operation produced the same request hash")
	}

	changed := &hubv1.ResolveApprovalRequest{
		WorkspaceId:  msg.GetWorkspaceId(),
		ApprovalId:   msg.GetApprovalId(),
		Decision:     hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED,
		DecisionNote: msg.GetDecisionNote(),
	}
	changedHash, err := idempotency.HashRequest("approval.ResolveApproval", changed)
	if err != nil {
		t.Fatalf("HashRequest changed: %v", err)
	}
	if changedHash == first {
		t.Fatal("different payload produced the same request hash")
	}
}

func TestAcquireRejectsOversizedKeyBeforeDatabase(t *testing.T) {
	ctx := t.Context()
	key := strings.Repeat("k", idempotency.MaxKeyLen+1)

	_, _, err := idempotency.AcquireHashed(ctx, nil, uuid.New(), key,
		"approval.ResolveApproval", "hash", time.Now(), idempotency.DefaultTTL)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized key error = %v, want InvalidArgument", err)
	}

	_, err = idempotency.Acquire(ctx, nil, uuid.New(), key,
		"approval.ResolveApproval", &hubv1.ResolveApprovalRequest{}, &hubv1.ResolveApprovalResponse{},
		time.Now(), idempotency.DefaultTTL)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized key (Acquire) error = %v, want InvalidArgument", err)
	}
}
