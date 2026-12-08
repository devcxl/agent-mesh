package memory

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestTrustClampingAndAcyclicSupersede(t *testing.T) {
	if level, downgraded := clampTrustLevel(TrustVerified, false); level != TrustAgentInferred || !downgraded {
		t.Fatalf("device verified claim not downgraded: %s downgraded=%v", level, downgraded)
	}
	if level, downgraded := clampTrustLevel(TrustVerified, true); level != TrustVerified || downgraded {
		t.Fatalf("user verified claim must stay verified: %s downgraded=%v", level, downgraded)
	}

	req := WriteRequest{
		WorkspaceID: uuid.New(),
		Content:     "agent wrote this",
		TrustLevel:  TrustVerified,
	}
	if err := NormalizeWriteRequest(&req); err != nil {
		t.Fatalf("NormalizeWriteRequest: %v", err)
	}
	if req.TrustLevel != TrustAgentInferred {
		t.Fatalf("expected downgraded trust, got %s", req.TrustLevel)
	}
	var metadata map[string]any
	if err := json.Unmarshal(req.Metadata, &metadata); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	if metadata["trust_downgraded"] != true {
		t.Fatalf("missing trust_downgraded flag: %v", metadata)
	}

	oldID, newID, newestID := uuid.New(), uuid.New(), uuid.New()
	if err := validateSupersede(oldID, newID, true); err != nil {
		t.Fatalf("active supersede rejected: %v", err)
	}
	if err := validateSupersede(oldID, oldID, true); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("self supersede must fail, got %v", err)
	}
	// oldID has already been superseded by newID; it can no longer point at newestID,
	// which keeps the chain strictly forward/acyclic.
	if err := validateSupersede(oldID, newestID, false); !errors.Is(err, ErrSupersedeTargetNotFound) {
		t.Fatalf("superseded target must be rejected, got %v", err)
	}
	if err := validateSupersede(newID, newestID, true); err != nil {
		t.Fatalf("forward chain extension rejected: %v", err)
	}
}

func TestDeterministicExtractorTrust(t *testing.T) {
	userMessage, assistantMessage := uuid.New(), uuid.New()
	result, err := DeterministicExtractor{}.Extract(context.Background(), ExtractionInput{
		Blocks: []MessageBlock{
			{MessageID: userMessage, Role: "user", BlockType: "text", Content: "remember: deploy on fridays"},
			{MessageID: assistantMessage, Role: "assistant", BlockType: "text", Content: "preference: use tabs"},
		},
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(result.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(result.Candidates))
	}
	if result.Candidates[0].TrustLevel != TrustVerified {
		t.Fatalf("user statement should be verified, got %s", result.Candidates[0].TrustLevel)
	}
	if result.Candidates[1].TrustLevel != TrustAgentInferred {
		t.Fatalf("assistant statement should be agent_inferred, got %s", result.Candidates[1].TrustLevel)
	}
	if result.Candidates[1].MemoryType != MemoryTypePreference {
		t.Fatalf("preference marker not honored: %s", result.Candidates[1].MemoryType)
	}
}

func TestComputeInputHashStability(t *testing.T) {
	sessionID := uuid.New()
	messageID := uuid.New()
	first := ComputeInputHash(sessionID, &messageID, 3)
	if again := ComputeInputHash(sessionID, &messageID, 3); again != first {
		t.Fatalf("hash not stable: %s != %s", first, again)
	}
	if changed := ComputeInputHash(sessionID, &messageID, 4); changed == first {
		t.Fatalf("hash must change with message count")
	}
	if noWatermark := ComputeInputHash(sessionID, nil, 3); noWatermark == first {
		t.Fatalf("hash must change with watermark")
	}
}
