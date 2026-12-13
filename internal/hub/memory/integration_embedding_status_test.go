package memory

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/db"
)

// TestPersistExtractionCandidateStoresDurableEmbeddingStatus drives the
// production persist path so the assertion covers the real 00021 columns, not
// just the in-memory candidate fields.
func TestPersistExtractionCandidateStoresDurableEmbeddingStatus(t *testing.T) {
	sysPool, _ := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	embedding := make([]float32, EmbeddingDimensions)
	embedding[0] = 1
	modelID := f.modelID

	cases := []struct {
		name       string
		status     string
		withVector bool
		errText    string
		wantStatus string
		wantHasVec bool
		wantErr    bool
		wantTried  bool
	}{
		{name: "ready", status: EmbeddingStatusReady, withVector: true, wantStatus: EmbeddingStatusReady, wantHasVec: true, wantTried: true},
		{name: "failed", status: EmbeddingStatusFailed, errText: "provider 503", wantStatus: EmbeddingStatusFailed, wantErr: true, wantTried: true},
		{name: "skipped", status: EmbeddingStatusSkipped, wantStatus: EmbeddingStatusSkipped},
	}

	for _, tc := range cases {
		content := "embedding status " + tc.name + " " + f.token
		candidate := Candidate{
			MemoryType:             MemoryTypeFact,
			Content:                content,
			Importance:             5,
			Confidence:             1,
			TrustLevel:             TrustUnverified,
			SourceMessageID:        &f.messageAID,
			EmbeddingStatus:        tc.status,
			EmbeddingErrorRedacted: tc.errText,
		}
		attempted := time.Now().UTC()
		if tc.wantTried {
			candidate.EmbeddingAttemptedAt = &attempted
		}
		if tc.withVector {
			candidate.Embedding = embedding
			candidate.EmbeddingModelID = &modelID
			candidate.EmbeddingModelCode = f.modelCode
		}

		var memoryID pgtype.UUID
		err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			id, err := persistCandidate(ctx, db.New(tx), PersistParams{
				WorkspaceID:        f.wsAID,
				SessionID:          f.sessionAID,
				EmbeddingModelID:   &f.modelID,
				EmbeddingModelCode: f.modelCode,
			}, candidate, DefaultSupersedeThreshold, DefaultMaxSupersedes)
			if err != nil {
				return err
			}
			memoryID = uuidToPG(id)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: persistCandidate: %v", tc.name, err)
		}

		var status, errText string
		var hasVector, hasAttempted bool
		if err := sysPool.QueryRow(ctx, `
			SELECT embedding_status, embedding_error_redacted,
			       embedding IS NOT NULL, embedding_attempted_at IS NOT NULL
			FROM memories WHERE id = $1`, memoryID).Scan(&status, &errText, &hasVector, &hasAttempted); err != nil {
			t.Fatalf("%s: read status: %v", tc.name, err)
		}
		if status != tc.wantStatus || hasVector != tc.wantHasVec || hasAttempted != tc.wantTried {
			t.Fatalf("%s: status=%q vector=%v attempted=%v, want %q/%v/%v",
				tc.name, status, hasVector, hasAttempted, tc.wantStatus, tc.wantHasVec, tc.wantTried)
		}
		if tc.wantErr && errText == "" {
			t.Fatalf("%s: failed row lost its redacted error", tc.name)
		}
		if !tc.wantErr && errText != "" {
			t.Fatalf("%s: unexpected error %q", tc.name, errText)
		}
	}
}
