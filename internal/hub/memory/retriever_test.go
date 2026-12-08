package memory

import (
	"testing"

	"github.com/google/uuid"
)

func TestFuseRRFMath(t *testing.T) {
	idA, idB, idC := uuid.New(), uuid.New(), uuid.New()
	ws := uuid.New()
	vector := []VectorCandidate{
		{MemoryID: idA, WorkspaceID: &ws, MemoryType: MemoryTypeFact, Importance: 5, Score: 0.9},
		{MemoryID: idB, WorkspaceID: &ws, MemoryType: MemoryTypeFact, Importance: 5, Score: 0.8},
	}
	text := []TextCandidate{
		{MemoryID: idB, WorkspaceID: &ws, MemoryType: MemoryTypeFact, Importance: 5, Score: 0.7},
		{MemoryID: idC, WorkspaceID: &ws, MemoryType: MemoryTypeFact, Importance: 5, Score: 0.6},
	}
	const k = 60
	hits := FuseRRF(vector, text, k, 10)
	if len(hits) != 3 {
		t.Fatalf("expected 3 fused hits, got %d", len(hits))
	}
	if hits[0].MemoryID != idB || hits[1].MemoryID != idA || hits[2].MemoryID != idC {
		t.Fatalf("unexpected order: %s %s %s", hits[0].MemoryID, hits[1].MemoryID, hits[2].MemoryID)
	}

	want := map[uuid.UUID]float64{
		idB: 1.0/float64(k+2) + 1.0/float64(k+1),
		idA: 1.0 / float64(k+1),
		idC: 1.0 / float64(k+2),
	}
	for _, hit := range hits {
		if diff := hit.RRFScore - want[hit.MemoryID]; diff > 1e-12 || diff < -1e-12 {
			t.Fatalf("rrf score mismatch for %s: got %v want %v", hit.MemoryID, hit.RRFScore, want[hit.MemoryID])
		}
	}
	if hits[0].VectorRank != 2 || hits[0].TextRank != 1 {
		t.Fatalf("unexpected ranks for fused hit: %+v", hits[0])
	}
	if hits[0].VectorScore != 0.8 || hits[0].TextScore != 0.7 {
		t.Fatalf("unexpected score breakdown: %+v", hits[0])
	}

	limited := FuseRRF(vector, text, k, 2)
	if len(limited) != 2 {
		t.Fatalf("limit not applied: %d", len(limited))
	}
}
