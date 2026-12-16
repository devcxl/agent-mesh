package auth_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func TestBootstrapDefaultAgentModel(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	providerID, modelID := uuid.New(), uuid.New()
	modelCode := "bootstrap-agent-model-" + uuid.NewString()[:8]
	ownerA := "bootstrap-agent-a-" + uuid.NewString() + "@example.invalid"
	ownerB := "bootstrap-agent-b-" + uuid.NewString() + "@example.invalid"
	ownerC := "bootstrap-agent-c-" + uuid.NewString() + "@example.invalid"

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "bootstrap-provider-"+providerID.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, $3, 'Bootstrap Model', 8192, 2048)`,
			modelID, providerID, modelCode)
		return err
	}); err != nil {
		t.Fatalf("seed model: %v", err)
	}

	var users, workspaces []uuid.UUID
	t.Cleanup(func() {
		cleanCtx := context.Background()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if len(workspaces) > 0 {
				if _, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, workspaces); err != nil {
					t.Logf("cleanup workspaces: %v", err)
				}
			}
			if len(users) > 0 {
				if _, err := tx.Exec(ctx, `DELETE FROM enrollment_tokens WHERE created_by_user_id = ANY($1)`, users); err != nil {
					t.Logf("cleanup tokens: %v", err)
				}
				if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, users); err != nil {
					t.Logf("cleanup users: %v", err)
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID); err != nil {
				t.Logf("cleanup model: %v", err)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID); err != nil {
				t.Logf("cleanup provider: %v", err)
			}
			return nil
		})
	})

	// 1. Seed by unique model_code.
	resA, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:        ownerA,
		OwnerPassword:     "bootstrap-agent-pass-123",
		WorkspaceName:     "Bootstrap Agent A",
		BcryptCost:        bcrypt.MinCost,
		DefaultAgentModel: modelCode,
	})
	if err != nil {
		t.Fatalf("Bootstrap A: %v", err)
	}
	users = append(users, resA.UserID)
	workspaces = append(workspaces, resA.WorkspaceID)
	if !resA.CreatedDefaultAgent || resA.DefaultAgentID == uuid.Nil {
		t.Fatalf("expected seeded default agent, got %+v", resA)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var (
			wsID, gotModelID uuid.UUID
			name, role       string
			isDefault        bool
		)
		if err := tx.QueryRow(ctx, `
			SELECT workspace_id, model_id, name, role_type, is_default
			FROM agents WHERE id = $1`, resA.DefaultAgentID,
		).Scan(&wsID, &gotModelID, &name, &role, &isDefault); err != nil {
			return err
		}
		if wsID != resA.WorkspaceID || gotModelID != modelID || name != "default" || role != "primary" || !isDefault {
			t.Fatalf("seeded agent = ws=%s model=%s name=%s role=%s default=%v", wsID, gotModelID, name, role, isDefault)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify seeded agent: %v", err)
	}

	// 2. Re-running bootstrap reuses the existing agent and never duplicates it.
	resA2, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:        ownerA,
		OwnerPassword:     "bootstrap-agent-pass-123",
		WorkspaceName:     "Bootstrap Agent A",
		BcryptCost:        bcrypt.MinCost,
		DefaultAgentModel: modelCode,
	})
	if err != nil {
		t.Fatalf("Bootstrap A2: %v", err)
	}
	if resA2.CreatedDefaultAgent || resA2.DefaultAgentID != resA.DefaultAgentID {
		t.Fatalf("idempotent bootstrap agent = %+v, want existing %s", resA2, resA.DefaultAgentID)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM agents WHERE workspace_id = $1`, resA.WorkspaceID).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			t.Fatalf("workspace agent count = %d, want 1", count)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify agent count: %v", err)
	}

	// 3. Seed by model UUID for a second owner.
	resB, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:        ownerB,
		OwnerPassword:     "bootstrap-agent-pass-123",
		WorkspaceName:     "Bootstrap Agent B",
		BcryptCost:        bcrypt.MinCost,
		DefaultAgentModel: modelID.String(),
	})
	if err != nil {
		t.Fatalf("Bootstrap B: %v", err)
	}
	users = append(users, resB.UserID)
	workspaces = append(workspaces, resB.WorkspaceID)
	if !resB.CreatedDefaultAgent || resB.DefaultAgentID == uuid.Nil {
		t.Fatalf("expected seeded default agent by UUID, got %+v", resB)
	}

	// 4. Unknown model fails the bootstrap transaction and creates nothing.
	if _, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:        ownerC,
		OwnerPassword:     "bootstrap-agent-pass-123",
		WorkspaceName:     "Bootstrap Agent C",
		BcryptCost:        bcrypt.MinCost,
		DefaultAgentModel: "missing-" + uuid.NewString(),
	}); err == nil {
		t.Fatal("Bootstrap with unknown default agent model succeeded")
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE email = $1`, ownerC).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Fatalf("failed bootstrap left %d users behind", count)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify failed bootstrap cleanup: %v", err)
	}
}
