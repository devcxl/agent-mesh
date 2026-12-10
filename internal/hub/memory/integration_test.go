package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/builtin"
)

type memoryFixture struct {
	token       string
	aliceID     uuid.UUID
	bobID       uuid.UUID
	wsAID       uuid.UUID
	wsBID       uuid.UUID
	providerID  uuid.UUID
	modelID     uuid.UUID
	modelCode   string
	agentAID    uuid.UUID
	agentBID    uuid.UUID
	sessionAID  uuid.UUID
	sessionBID  uuid.UUID
	messageAID  uuid.UUID
	messageBID  uuid.UUID
	globalMemID uuid.UUID
}

func seedMemoryFixtures(t *testing.T, sysPool *pgxpool.Pool) *memoryFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	token := "mem-it-" + uuid.NewString()
	f := &memoryFixture{
		token:      token,
		aliceID:    uuid.New(),
		bobID:      uuid.New(),
		wsAID:      uuid.New(),
		wsBID:      uuid.New(),
		providerID: uuid.New(),
		modelID:    uuid.New(),
		modelCode:  "mem-model-" + uuid.NewString(),
		agentAID:   uuid.New(),
		agentBID:   uuid.New(),
		sessionAID: uuid.New(),
		sessionBID: uuid.New(),
		messageAID: uuid.New(),
		messageBID: uuid.New(),
	}

	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name) VALUES
				($1, $3, 'Memory Alice'),
				($2, $4, 'Memory Bob')`,
			f.aliceID, f.bobID,
			"mem-alice-"+f.aliceID.String()+"@example.invalid",
			"mem-bob-"+f.bobID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id) VALUES
				($1, $3, $5),
				($2, $4, $6)`,
			f.wsAID, f.wsBID,
			"mem-ws-a-"+token, "mem-ws-b-"+token,
			f.aliceID, f.bobID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $4, 'owner')`,
			f.wsAID, f.wsBID, f.aliceID, f.bobID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.providerID, "mem-provider-"+token,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, $3, 'Memory Model', 8192, 2048)`,
			f.modelID, f.providerID, f.modelCode,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'mem-agent-a', $5, true),
				($2, $4, 'mem-agent-b', $5, true)`,
			f.agentAID, f.agentBID, f.wsAID, f.wsBID, f.modelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, status) VALUES
				($1, $3, $5, 'completed'),
				($2, $4, $6, 'completed')`,
			f.sessionAID, f.sessionBID, f.wsAID, f.wsBID, f.agentAID, f.agentBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, role, status) VALUES
				($1, $3, 'user', 'completed'),
				($2, $4, 'user', 'completed')`,
			f.messageAID, f.messageBID, f.sessionAID, f.sessionBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (message_id, session_id, seq_index, block_type, content) VALUES
				($1, $3, 0, 'text', 'remember: alpha workspace memo'),
				($2, $4, 0, 'text', 'remember: beta workspace memo')`,
			f.messageAID, f.messageBID, f.sessionAID, f.sessionBID,
		); err != nil {
			return err
		}

		globalID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO memories (id, workspace_id, memory_type, content, trust_level, metadata)
			VALUES ($1, NULL, 'fact', 'global shared memo', 'verified', $2)`,
			globalID, []byte(`{"fixture":"`+token+`"}`),
		); err != nil {
			return err
		}
		f.globalMemID = globalID
		return nil
	})
	if err != nil {
		t.Fatalf("seed memory fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if err := db.WithSystemTx(cleanupCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM memories WHERE workspace_id IN ($1, $2)`, f.wsAID, f.wsBID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM memories WHERE workspace_id IS NULL AND metadata->>'fixture' = $1`, token); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, f.wsAID, f.wsBID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.providerID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id IN ($1, $2)`, f.aliceID, f.bobID); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Errorf("cleanup memory fixtures: %v", err)
		}
	})

	return f
}

func insertMemoryTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, content string, embedding []float32, modelID *uuid.UUID, modelCode string, metadata []byte) (uuid.UUID, error) {
	mem, err := db.New(tx).MemoryInsert(ctx, db.MemoryInsertParams{
		WorkspaceID:        uuidToPG(workspaceID),
		MemoryType:         MemoryTypeFact,
		Content:            content,
		Embedding:          vectorFor(embedding),
		Importance:         5,
		Confidence:         1,
		Metadata:           ensureJSON(metadata),
		EmbeddingModelID:   uuidPtrToPG(modelID),
		EmbeddingModelCode: stringPtr(modelCode),
		TrustLevel:         TrustUnverified,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return pgToUUID(mem.ID), nil
}

func scopeFor(userID, workspaceID uuid.UUID) db.Scope {
	return db.Scope{UserID: &userID, WorkspaceID: &workspaceID}
}

func pgErrorCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestMemoryWorkspaceIsolationAndGlobalReads(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertMemoryTx(ctx, tx, f.wsAID, "alpha workspace memo", nil, nil, "", []byte(`{"fixture":"`+f.token+`"}`))
		return err
	}); err != nil {
		t.Fatalf("insert workspace A memory: %v", err)
	}
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.bobID, f.wsBID), func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertMemoryTx(ctx, tx, f.wsBID, "beta workspace memo", nil, nil, "", []byte(`{"fixture":"`+f.token+`"}`))
		return err
	}); err != nil {
		t.Fatalf("insert workspace B memory: %v", err)
	}

	retriever := NewRetriever(DefaultRRFK)
	search := func(userID, wsID uuid.UUID) []Hit {
		var hits []Hit
		err := db.WithScopeReadOnlyTx(ctx, appPool, scopeFor(userID, wsID), func(ctx context.Context, tx pgx.Tx) error {
			result, err := retriever.SearchTx(ctx, tx, SearchRequest{
				WorkspaceID: wsID,
				QueryText:   "memo",
				Limit:       10,
			})
			if err != nil {
				return err
			}
			hits = result.Hits
			return nil
		})
		if err != nil {
			t.Fatalf("workspace %s search: %v", wsID, err)
		}
		return hits
	}

	hitsA := search(f.aliceID, f.wsAID)
	contentsA := hitContents(hitsA)
	if !contains(contentsA, "alpha workspace memo") || !contains(contentsA, "global shared memo") {
		t.Fatalf("workspace A missing expected memories: %v", contentsA)
	}
	if contains(contentsA, "beta workspace memo") {
		t.Fatalf("workspace A leaked workspace B memory: %v", contentsA)
	}
	var sawGlobal bool
	for _, hit := range hitsA {
		if hit.MemoryID == f.globalMemID {
			sawGlobal = hit.Global && hit.WorkspaceID == nil
		}
	}
	if !sawGlobal {
		t.Fatalf("global memory not readable with global flag: %+v", hitsA)
	}

	hitsB := search(f.bobID, f.wsBID)
	contentsB := hitContents(hitsB)
	if !contains(contentsB, "beta workspace memo") || contains(contentsB, "alpha workspace memo") {
		t.Fatalf("workspace B isolation broken: %v", contentsB)
	}

	// Direct primary-key read must also be workspace-scoped.
	if err := db.WithScopeReadOnlyTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).MemoryGetActive(ctx, db.MemoryGetActiveParams{
			ID:          uuidToPG(f.globalMemID),
			WorkspaceID: uuidToPG(f.wsAID),
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("cross-scope primary key read should miss, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("scoped get: %v", err)
	}
}

func TestMemoryGlobalWriteDenied(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertMemoryTx(ctx, tx, uuid.Nil, "global injection", nil, nil, "", nil)
		return err
	})
	if err == nil {
		t.Fatal("expected RLS denial for non-system global memory insert")
	}
	if code := pgErrorCode(err); code != "42501" {
		t.Fatalf("expected insufficient_privilege (42501), got %q: %v", code, err)
	}

	// The builtin handler denies it earlier, with a Connect permission error.
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		svc := NewService(ServiceConfig{})
		hctx := builtin.HandlerContext{
			Tx:          tx,
			Scope:       scopeFor(f.aliceID, f.wsAID),
			SessionID:   f.sessionAID,
			WorkspaceID: f.wsAID,
			AgentID:     f.agentAID,
		}
		_, err := svc.handleWrite(ctx, hctx, json.RawMessage(`{"content":"global","workspace_id":null}`))
		var connectErr *connect.Error
		if !errors.As(err, &connectErr) || connectErr.Code() != connect.CodePermissionDenied {
			t.Fatalf("expected permission_denied for global write, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("global write builtin: %v", err)
	}

	// Cross-workspace targets are denied as well.
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		svc := NewService(ServiceConfig{})
		hctx := builtin.HandlerContext{Tx: tx, Scope: scopeFor(f.aliceID, f.wsAID), WorkspaceID: f.wsAID, SessionID: f.sessionAID, AgentID: f.agentAID}
		payload := `{"content":"cross ws","workspace_id":"` + f.wsBID.String() + `"}`
		_, err := svc.handleWrite(ctx, hctx, json.RawMessage(payload))
		var connectErr *connect.Error
		if !errors.As(err, &connectErr) || connectErr.Code() != connect.CodePermissionDenied {
			t.Fatalf("expected permission_denied for cross-workspace write, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("cross-workspace builtin: %v", err)
	}
}

func TestMemoryHybridSearchIterativeScanAndModelBinding(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	embedding := make([]float32, EmbeddingDimensions)
	embedding[0] = 1
	otherEmbedding := make([]float32, EmbeddingDimensions)
	otherEmbedding[1] = 1

	var boundID, otherID uuid.UUID
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		var err error
		boundID, err = insertMemoryTx(ctx, tx, f.wsAID, "vector bound memory", embedding, &f.modelID, f.modelCode, nil)
		if err != nil {
			return err
		}
		otherID, err = insertMemoryTx(ctx, tx, f.wsAID, "vector other model memory", otherEmbedding, &f.modelID, "other-"+f.modelCode, nil)
		return err
	}); err != nil {
		t.Fatalf("insert vector memories: %v", err)
	}

	if err := db.WithScopeReadOnlyTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		retriever := NewRetriever(DefaultRRFK)
		result, err := retriever.SearchTx(ctx, tx, SearchRequest{
			WorkspaceID:        f.wsAID,
			QueryEmbedding:     embedding,
			EmbeddingModelID:   f.modelID,
			EmbeddingModelCode: f.modelCode,
			QueryText:          "vector memory",
			Limit:              10,
		})
		if err != nil {
			t.Fatalf("hybrid search (hnsw.iterative_scan): %v", err)
		}
		if result.VectorCandidates == 0 {
			t.Fatalf("expected vector candidates, got none")
		}
		var sawBound bool
		for _, hit := range result.Hits {
			if hit.MemoryID == otherID && hit.VectorRank != 0 {
				t.Fatalf("vector retrieval returned memory bound to a different embedding model: %+v", hit)
			}
			if hit.MemoryID == boundID {
				sawBound = true
				if hit.VectorRank <= 0 {
					t.Fatalf("bound memory missing vector rank: %+v", hit)
				}
			}
		}
		if !sawBound {
			t.Fatalf("bound vector memory not returned: %+v", result.Hits)
		}
		return nil
	}); err != nil {
		t.Fatalf("vector search: %v", err)
	}
}

func systemRunStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) string {
	t.Helper()
	var status string
	if err := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status FROM memory_extraction_runs WHERE id = $1`, runID).Scan(&status)
	}); err != nil {
		t.Fatalf("read run status: %v", err)
	}
	return status
}

func hitContents(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, hit := range hits {
		out = append(out, hit.Content)
	}
	return out
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if strings.Contains(value, want) {
			return true
		}
	}
	return false
}

func TestRetrieverPushesFiltersBeforeSQLLimit(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedMemoryFixtures(t, sysPool)
	ctx := context.Background()

	var wantID uuid.UUID
	if err := db.WithScopeTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		for i := 0; i < 50; i++ {
			if _, err := q.MemoryInsert(ctx, db.MemoryInsertParams{
				WorkspaceID: uuidToPG(f.wsAID),
				MemoryType:  MemoryTypeFact,
				Content:     fmt.Sprintf("needle low-priority fact %02d", i),
				Importance:  1,
				Confidence:  1,
				Metadata:    ensureJSON(nil),
				TrustLevel:  TrustUnverified,
			}); err != nil {
				return err
			}
		}
		inserted, err := q.MemoryInsert(ctx, db.MemoryInsertParams{
			WorkspaceID: uuidToPG(f.wsAID),
			MemoryType:  MemoryTypePreference,
			Content:     "needle high-priority preference",
			Importance:  9,
			Confidence:  1,
			Metadata:    ensureJSON(nil),
			TrustLevel:  TrustUnverified,
		})
		if err != nil {
			return err
		}
		wantID = pgToUUID(inserted.ID)
		return nil
	}); err != nil {
		t.Fatalf("seed filtered memories: %v", err)
	}

	if err := db.WithScopeReadOnlyTx(ctx, appPool, scopeFor(f.aliceID, f.wsAID), func(ctx context.Context, tx pgx.Tx) error {
		result, err := NewRetriever(DefaultRRFK).SearchTx(ctx, tx, SearchRequest{
			WorkspaceID:    f.wsAID,
			QueryText:      "needle",
			Limit:          5,
			CandidateLimit: 5,
			MemoryTypes:    []string{MemoryTypePreference},
			MinImportance:  8,
		})
		if err != nil {
			return err
		}
		if len(result.Hits) != 1 || result.Hits[0].MemoryID != wantID {
			t.Fatalf("filters were not applied before LIMIT: hits=%+v", result.Hits)
		}
		return nil
	}); err != nil {
		t.Fatalf("filtered search: %v", err)
	}
}
