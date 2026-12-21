// Package testhub builds an in-process Agent-Mesh Hub for end-to-end tests.
//
// It wires the same service graph that cmd/agent-hub constructs in production
// (auth, vault, catalog, board, approval, gateway, flusher, reaper) against a
// real PostgreSQL database provisioned by db.OpenTestPools, then exposes the
// real dual-plane HTTP handlers through httptest servers. Tests exercise the
// public ConnectRPC/SSE contracts, not the service structs directly.
//
// The package is test infrastructure only: it is never imported by cmd/*.
package testhub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protojson"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/admin"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/delegation"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
	"github.com/devcxl/agent-mesh/internal/hub/reaper"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
	"github.com/devcxl/agent-mesh/internal/hub/tagging"
	"github.com/devcxl/agent-mesh/internal/hub/taskboard"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/hub/wgrelay"
	"github.com/devcxl/agent-mesh/internal/protocol"
	"github.com/devcxl/agent-mesh/web"
)

// Options customizes a test Hub instance. Zero values pick safe defaults.
type Options struct {
	// OwnerEmail and OwnerPassword are the bootstrap local-login credentials.
	OwnerEmail    string
	OwnerPassword string
	OwnerName     string
	// RunStartupReconcile runs the reaper's global convergence pass before
	// serving. It is off by default because the shared CI database hosts other
	// packages' fixtures concurrently.
	RunStartupReconcile bool
	// EnableTaskDispatch wires the board's dependency/dispatch gate, so
	// StartTaskSession routes to an eligible device and persists queued sessions
	// exactly like cmd/agent-hub. It stays opt-in so existing fixtures that start
	// a session without a device grant keep their historical behaviour; suites
	// that assert dispatch must opt in and seed a device.
	EnableTaskDispatch bool
	// EnablePasskey configures WebAuthn for the test origin. The RP ID is
	// derived from the public listener; the browser must reach it as localhost
	// so the RP ID is a registrable domain suffix (Chromium rejects IP literals).
	EnablePasskey bool
	// PasskeyRPName is the WebAuthn display name; empty uses "Agent Mesh E2E".
	PasskeyRPName string
	// EnableEmbedder wires a deterministic in-process embedder into the admin
	// service so SearchMemories returns HYBRID and ReembedMemories mutates real
	// rows. It stays opt-in so suites that do not exercise embeddings keep the
	// text-only behavior.
	EnableEmbedder bool
}

// Hub is a fully wired in-process Hub reachable over two httptest servers.
//
// PublicURL exposes the public plane (public RPCs + SSE + static assets).
// InternalURL exposes the WireGuard plane (all node control RPCs).
type Hub struct {
	PublicURL   string
	InternalURL string

	SysPool *pgxpool.Pool
	AppPool *pgxpool.Pool

	// Bootstrap holds the seeded owner, personal workspace, and default board.
	Bootstrap *auth.BootstrapResult
	// OwnerEmail / OwnerPassword are the credentials to pass to LoginLocal.
	OwnerEmail    string
	OwnerPassword string
	// AgentID is a workspace-local default agent seeded for StartTaskSession.
	AgentID uuid.UUID

	// Admin fixtures. They exist so admin-console tests can
	// exercise rosters, device grants, and secret bindings without inventing
	// rows: a second workspace member, a granted device with an endpoint, a
	// global secret bound to a provider, and a notification channel.
	SecondUserID       uuid.UUID
	SecondUserEmail    string
	SecondUserPassword string
	SecondUserRole     string
	// WorkspaceAdmin* is a system member who is workspace owner/admin. The
	// catalog/secret tests use it to prove workspace-RBAC management without
	// system-admin catalog writes.
	WorkspaceAdminUserID   uuid.UUID
	WorkspaceAdminEmail    string
	WorkspaceAdminPassword string
	DeviceID               uuid.UUID
	GlobalSecretID         uuid.UUID
	WorkspaceSecretID      uuid.UUID
	SecretProviderID       uuid.UUID
	NotificationChannelID  uuid.UUID

	// Admin fixtures. Usage rows feed GetUsageSummary /
	// ListUsageRecords; memory rows exercise list/search/verify/delete over the
	// real Hub. The embedded memory is bound to the same test model as the
	// embedding pipeline so has_embedding and trust filters are real.
	UsageSessionID     uuid.UUID
	UsageMessageID     uuid.UUID
	UsageDelegationID  uuid.UUID
	UsageSnapshotID    uuid.UUID
	UsageSnapshotStart time.Time
	UsageSnapshotEnd   time.Time
	MemoryVerifiedID   uuid.UUID
	MemoryUnverifiedID uuid.UUID
	MemoryGlobalID     uuid.UUID

	Broker  *gateway.Broker
	Flusher *gateway.Flusher
	Reaper  *reaper.Reaper

	public   *httptest.Server
	internal *httptest.Server
	cancel   context.CancelFunc
}

// New provisions a fresh isolated tenant (owner + workspace + board + agent) and
// starts the in-process Hub. It skips the calling test when DATABASE_URL is unset
// and cleans up every fixture it created when the test finishes.
func New(t *testing.T, opts Options) *Hub {
	t.Helper()

	sysPool, appPool := db.OpenTestPools(t)
	return start(t, sysPool, appPool, opts)
}

func start(t *testing.T, sysPool, appPool *pgxpool.Pool, opts Options) *Hub {
	t.Helper()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	email := strings.TrimSpace(opts.OwnerEmail)
	if email == "" {
		email = fmt.Sprintf("e2e-owner-%s@example.invalid", uuid.NewString())
	}
	password := opts.OwnerPassword
	if password == "" {
		password = "e2e-password-" + uuid.NewString()
	}
	ownerName := strings.TrimSpace(opts.OwnerName)
	if ownerName == "" {
		ownerName = "E2E Owner"
	}

	bootstrap, err := auth.Bootstrap(ctx, sysPool, auth.BootstrapOptions{
		OwnerEmail:       email,
		OwnerDisplayName: ownerName,
		OwnerPassword:    password,
		WorkspaceName:    "E2E Workspace",
		// The DB round trip dominates; bcrypt cost only slows the login path.
		BcryptCost: bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("testhub: bootstrap owner: %v", err)
	}

	providerID, modelID, agentID := uuid.New(), uuid.New(), uuid.New()
	secondUserID, deviceID, channelID := uuid.New(), uuid.New(), uuid.New()
	usageSessionID, usageMessageID, usageDelegationID := uuid.New(), uuid.New(), uuid.New()
	usageSnapshotID := uuid.New()
	usageSnapshotEnd := time.Now().UTC().Truncate(24 * time.Hour)
	usageSnapshotEnd = time.Date(usageSnapshotEnd.Year(), usageSnapshotEnd.Month(), 1, 0, 0, 0, 0, time.UTC)
	usageSnapshotStart := usageSnapshotEnd.AddDate(0, -1, 0)
	memoryVerifiedID, memoryUnverifiedID, memoryGlobalID := uuid.New(), uuid.New(), uuid.New()
	secondUserEmail := fmt.Sprintf("e2e-member-%s@example.invalid", uuid.NewString())
	secondUserPassword := "e2e-member-password-" + uuid.NewString()
	secondUserHash, err := bcrypt.GenerateFromPassword([]byte(secondUserPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("testhub: hash second user password: %v", err)
	}
	workspaceAdminID := uuid.New()
	workspaceAdminEmail := fmt.Sprintf("e2e-ws-admin-%s@example.invalid", uuid.NewString())
	workspaceAdminPassword := "e2e-ws-admin-password-" + uuid.NewString()
	workspaceAdminHash, err := bcrypt.GenerateFromPassword([]byte(workspaceAdminPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("testhub: hash workspace admin password: %v", err)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "e2e-provider-"+providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, $3, 'E2E Model', 8192, 2048)`,
			modelID, providerID, "e2e-model-"+modelID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, $3, $4, true)`,
			agentID, bootstrap.WorkspaceID, "e2e-agent", modelID); err != nil {
			return err
		}
		// Second human user with a plain member role in the owner workspace.
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
			VALUES ($1, $2, 'E2E Member', 'member', 'active', 'local', $3)`,
			secondUserID, secondUserEmail, string(secondUserHash)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'member')`,
			bootstrap.WorkspaceID, secondUserID); err != nil {
			return err
		}
		// Workspace owner/admin without a system role: can manage workspace
		// secrets and notification channels, but not the global modelcatalog.
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
			VALUES ($1, $2, 'E2E Workspace Admin', 'member', 'active', 'local', $3)`,
			workspaceAdminID, workspaceAdminEmail, string(workspaceAdminHash)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'admin')`,
			bootstrap.WorkspaceID, workspaceAdminID); err != nil {
			return err
		}
		// Granted device with one endpoint, owned by the bootstrap owner.
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, status, owner_user_id, last_seen_at)
			VALUES ($1, $2, 'e2e-granted-device', 'server_node', 'worker_node', 'online', $3, now())`,
			deviceID, "e2e-device-"+deviceID.String(), bootstrap.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
			VALUES ($1, $2, 'execute', $3)`,
			deviceID, bootstrap.WorkspaceID, bootstrap.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_endpoints (device_id, service_type, protocol, port, health_status)
			VALUES ($1, 'agent_runtime', 'grpc', 5010, 'healthy')`,
			deviceID); err != nil {
			return err
		}
		// Workspace-scoped notification channel; contains no secret material.
		if _, err := tx.Exec(ctx, `
			INSERT INTO notification_channels (id, user_id, workspace_id, channel_type, name, config)
			VALUES ($1, $2, $3, 'webhook', 'e2e-notify', '{"url":"https://example.invalid/hook"}'::jsonb)`,
			channelID, bootstrap.UserID, bootstrap.WorkspaceID); err != nil {
			return err
		}
		// Admin usage fixture: one completed session with two settled
		// messages and one delegation. Spend is deliberately inconsistent with
		// message cost so tests can distinguish session accounting from
		// message-level series.
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, title, max_budget_usd, spent_usd,
				reserved_budget_usd, status, created_at, updated_at
			) VALUES ($1, $2, $3, 'Admin usage', 5.000000, 2.500000, 0.250000, 'completed', now() - interval '2 hours', now() - interval '1 hour')`,
			usageSessionID, bootstrap.WorkspaceID, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, device_id, model_id, role, status, token_usage, cost_usd, created_at, settled_at)
			VALUES ($1, $2, $3, $4, 'assistant', 'completed', '{"input":100,"output":50}'::jsonb, 1.250000, now() - interval '110 minutes', now() - interval '100 minutes')`,
			usageMessageID, usageSessionID, deviceID, modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (session_id, device_id, model_id, role, status, token_usage, cost_usd, created_at, settled_at)
			VALUES ($1, $2, $3, 'assistant', 'completed', '{"input":10,"output":5}'::jsonb, 0.750000, now() - interval '80 minutes', now() - interval '70 minutes')`,
			usageSessionID, deviceID, modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agent_delegations (
				id, workspace_id, parent_session_id, source_agent_id, source_device_id,
				target_agent_id, target_device_id, budget_limit_usd, spent_usd,
				reserved_budget_usd, status, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $4, $5, 2.000000, 0.300000, 0.050000, 'completed', now() - interval '90 minutes', now() - interval '75 minutes')`,
			usageDelegationID, bootstrap.WorkspaceID, usageSessionID, agentID, deviceID); err != nil {
			return err
		}
		// Closed-period usage snapshot: the previous calendar month, captured
		// at rollover. Its totals are deliberately distinct from the live
		// session so the UI can prove it is reading history, not live rows.
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_period_snapshots (
				id, workspace_id, period_kind, period_start, period_end,
				total_spent_usd, reserved_usd, settled_message_cost_usd,
				delegation_spent_usd, delegation_reserved_usd,
				session_count, message_count, dimensions, generated_at, created_at
			) VALUES (
				$1, $2, 'budget_period', $3, $4,
				1.750000, 0.100000, 1.500000,
				0.200000, 0.020000,
				2, 3, '{"legacy_budget_period_spent_usd":"1.750000"}'::jsonb,
				$4, $4
			)`, usageSnapshotID, bootstrap.WorkspaceID, usageSnapshotStart, usageSnapshotEnd); err != nil {
			return err
		}
		// Memory fixtures: verified+embedded workspace row, unverified workspace
		// row without a vector, and a system-owned global row.
		if _, err := tx.Exec(ctx, `
			INSERT INTO memories (
				id, workspace_id, memory_type, content, embedding, importance, confidence,
				embedding_model_id, embedding_model_code, trust_level, embedding_status,
				embedding_attempted_at, created_at, updated_at
			) VALUES (
				$1, $2, 'procedural', 'E2E workspace runbook: postgres backups run nightly',
				array_fill(0.01::real, ARRAY[1536])::vector, 8, 0.950000,
				$3, $4, 'verified', 'ready',
				now() - interval '3 hours', now() - interval '3 hours', now() - interval '3 hours'
			)`, memoryVerifiedID, bootstrap.WorkspaceID, modelID, "e2e-model-"+modelID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO memories (
				id, workspace_id, memory_type, content, importance, confidence, trust_level,
				embedding_status, embedding_error_redacted, embedding_attempted_at,
				created_at, updated_at
			) VALUES (
				$1, $2, 'fact', 'E2E workspace note: deploy window is friday',
				5, 0.600000, 'unverified', 'failed', 'provider 503',
				now() - interval '2 hours', now() - interval '2 hours', now() - interval '2 hours'
			)`, memoryUnverifiedID, bootstrap.WorkspaceID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO memories (
				id, workspace_id, memory_type, content, importance, confidence, trust_level,
				created_at, updated_at
			) VALUES (
				$1, NULL, 'fact', 'E2E global policy: run tests before merge',
				9, 0.900000, 'verified', now() - interval '4 hours', now() - interval '4 hours'
			)`, memoryGlobalID)
		return err
	}); err != nil {
		t.Fatalf("testhub: seed agent/admin fixtures: %v", err)
	}

	// The public listener must exist before passkeys and local storage can bind
	// to the real origin. It starts with the real handler after construction.
	publicUnstarted := httptest.NewUnstartedServer(nil)
	publicURL := "http://" + publicUnstarted.Listener.Addr().String()
	if opts.EnablePasskey {
		// Chromium rejects IP-literal RP IDs, so the browser-visible origin must
		// be localhost even though httptest binds 127.0.0.1.
		publicURL = loopbackPublicURL(t, publicURL)
	}

	jwtKey := make([]byte, 32)
	if _, err := rand.Read(jwtKey); err != nil {
		t.Fatalf("testhub: generate jwt key: %v", err)
	}
	jwtMgr, err := auth.NewJWTManager(jwtKey)
	if err != nil {
		t.Fatalf("testhub: init jwt manager: %v", err)
	}
	authOpts := []auth.ServiceOption{}
	if opts.EnablePasskey {
		parsed, err := url.Parse(publicURL)
		if err != nil {
			t.Fatalf("testhub: parse public URL: %v", err)
		}
		rpName := strings.TrimSpace(opts.PasskeyRPName)
		if rpName == "" {
			rpName = "Agent Mesh E2E"
		}
		verifier, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{
			RPID:    parsed.Hostname(),
			RPName:  rpName,
			Origins: []string{publicURL},
		})
		if err != nil {
			t.Fatalf("testhub: init WebAuthn verifier: %v", err)
		}
		authOpts = append(authOpts, auth.WithPasskey(
			verifier,
			auth.NewDBPasskeyStore(appPool),
			auth.PasskeyRelyingParty{ID: parsed.Hostname(), DisplayName: rpName, AllowedOrigin: publicURL},
		))
	}
	authSvc, err := auth.NewService(appPool, jwtMgr, authOpts...)
	if err != nil {
		t.Fatalf("testhub: init auth service: %v", err)
	}
	authInterceptor, err := auth.NewConnectInterceptor(appPool, jwtMgr)
	if err != nil {
		t.Fatalf("testhub: init auth interceptor: %v", err)
	}
	adminOpts := []admin.Option{}
	if opts.EnableEmbedder {
		// The deterministic embedder makes hybrid search and the bounded
		// re-embed backfill exercise their real success path without any vendor
		// call. A sentinel query simulates a provider outage so both gates can
		// prove text degradation is visible.
		adminOpts = append(adminOpts, admin.WithEmbedder(testEmbedder{
			modelID:   modelID,
			modelCode: "e2e-model-" + modelID.String(),
		}))
	}
	adminSvc, err := admin.NewService(appPool, adminOpts...)
	if err != nil {
		t.Fatalf("testhub: init admin service: %v", err)
	}
	// Enrollment uses in-memory WireGuard/nftables/conntrack so a test Hub can
	// mint tokens and join devices without touching the host dataplane.
	enrollmentSvc := wgrelay.NewController(
		appPool,
		wgrelay.NewMemoryWireGuardManager(),
		&wgrelay.MemoryNFTablesApplier{},
		&wgrelay.MemoryConntrackFlusher{},
		jwtMgr,
		wgrelay.Config{
			DisableKernelSync: true,
			HubJoinURL:        publicURL,
			ActorExtractor: func(ctx context.Context) (*uuid.UUID, *uuid.UUID) {
				p, ok := auth.PrincipalFromContext(ctx)
				if !ok {
					return nil, nil
				}
				return p.UserID, p.DeviceID
			},
		},
	)

	kek := make([]byte, vault.KEKSize)
	if _, err := rand.Read(kek); err != nil {
		t.Fatalf("testhub: generate vault KEK: %v", err)
	}
	keyring, err := vault.NewKeyring("v1", kek)
	if err != nil {
		t.Fatalf("testhub: init vault keyring: %v", err)
	}
	catalogSvc, err := modelcatalog.NewService(appPool, modelcatalog.WithScopeExtractor(auth.ScopeFromContext))
	if err != nil {
		t.Fatalf("testhub: init catalog service: %v", err)
	}
	vaultSvc, err := vault.NewService(
		appPool,
		keyring,
		vault.WithCatalog(catalogSvc),
		vault.WithScopeExtractor(auth.ScopeFromContext),
	)
	if err != nil {
		t.Fatalf("testhub: init vault service: %v", err)
	}
	vaultHandler := vault.NewVaultServiceHandler(vaultSvc, catalogSvc)

	// Global secret plus a provider binding for admin-console secret/reference
	// coverage. The plaintext is generated here and never logged or returned;
	// LockSecretsGlobal keeps cross-package vault key rotation from touching it.
	db.LockSecretsGlobal(t, sysPool)
	ownerCtx := auth.ContextWithPrincipal(ctx, auth.Principal{UserID: &bootstrap.UserID, IsUser: true})
	secretMeta, err := vaultSvc.EncryptAndStoreAdmin(ownerCtx, db.Scope{UserID: &bootstrap.UserID}, vault.CreateSecretInput{
		Name:            "e2e-global-secret-" + uuid.NewString(),
		SecretType:      "api_key",
		Plaintext:       []byte("e2e-secret-" + uuid.NewString()),
		CreatedByUserID: &bootstrap.UserID,
	})
	if err != nil {
		t.Fatalf("testhub: seed global secret: %v", err)
	}
	workspaceSecret, err := vaultSvc.EncryptAndStore(ownerCtx, db.Scope{UserID: &bootstrap.UserID, WorkspaceID: &bootstrap.WorkspaceID}, vault.CreateSecretInput{
		WorkspaceID:     &bootstrap.WorkspaceID,
		Name:            "e2e-workspace-secret-" + uuid.NewString(),
		SecretType:      "git_token",
		Plaintext:       []byte("e2e-workspace-secret-" + uuid.NewString()),
		CreatedByUserID: &bootstrap.UserID,
	})
	if err != nil {
		t.Fatalf("testhub: seed workspace secret: %v", err)
	}
	secretProviderID := uuid.New()
	if _, err := catalogSvc.UpsertProvider(ctx, modelcatalog.ModelProviderInput{
		ID:           secretProviderID,
		Name:         "e2e-secret-provider-" + secretProviderID.String(),
		ProviderType: "openai_compatible",
		BaseURL:      "https://example.invalid",
		SecretID:     &secretMeta.ID,
		IsEnabled:    true,
	}); err != nil {
		t.Fatalf("testhub: seed secret-bound provider: %v", err)
	}

	boardPublisher := taskboard.NewInMemoryBoardEventPublisher(0)

	// Tag review and the task graph are public RPC surfaces the
	// desktop exercises directly; wire the real Hub implementations so the
	// in-process Hub matches cmd/agent-hub instead of answering Unimplemented.
	taskGraphSvc, err := taskboard.NewTaskGraphService(
		appPool,
		taskboard.WithTaskGraphEventPublisher(boardPublisher),
	)
	if err != nil {
		t.Fatalf("testhub: init deps service: %v", err)
	}
	broker := gateway.NewBroker(gateway.BrokerConfig{})
	boardOpts := []taskboard.BoardServiceOption{
		taskboard.WithBoardEventPublisher(boardPublisher),
		taskboard.WithBoardSessionInstructionPublisher(func(ctx context.Context, sessionID, messageID uuid.UUID, content string) {
			_, _ = broker.PublishSessionDelta(sessionID.String(), &hubv1.BlockDeltaEvent{
				MessageId:    messageID.String(),
				SeqIndex:     0,
				BlockType:    hubv1.BlockType_BLOCK_TYPE_TEXT,
				ContentDelta: content,
				IsFinal:      true,
				Role:         hubv1.MessageRole_MESSAGE_ROLE_USER,
			})
		}),
	}
	if opts.EnableTaskDispatch {
		// Gate start on dependencies and route to an eligible device exactly like
		// cmd/agent-hub; without it StartTaskSession skips PrepareTaskStart and
		// claims the caller's device.
		boardOpts = append(boardOpts, taskboard.WithBoardDependencyService(taskGraphSvc))
	}
	boardSvc, err := taskboard.NewBoardService(appPool, boardOpts...)
	if err != nil {
		t.Fatalf("testhub: init board service: %v", err)
	}
	tagPolicyCache := tagging.NewPolicyCache(tagging.PolicyCacheConfig{})
	tagAPI, err := tagging.NewAPI(tagging.APIConfig{
		Pool:           appPool,
		Publisher:      boardPublisher,
		ScopeExtractor: auth.ScopeFromContext,
		Policies:       tagPolicyCache,
	})
	if err != nil {
		t.Fatalf("testhub: init tagging api: %v", err)
	}

	flusher, err := gateway.NewFlusher(gateway.FlusherConfig{
		Pool:   appPool,
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("testhub: init flusher: %v", err)
	}

	notifier := e2eNotifier{recorder: notification.NewDBDeliveryRecorder(appPool)}
	approvalSvc, err := approval.NewService(approval.ServiceConfig{
		Pool:            appPool,
		ScopeExtractor:  auth.ScopeFromContext,
		WakeupPublisher: batchWakeupPublisher{broker: broker},
		Notifier:        notifier,
	})
	if err != nil {
		t.Fatalf("testhub: init approval service: %v", err)
	}
	notificationSvc, err := notification.NewService(notification.ServiceConfig{
		Pool:           appPool,
		Vault:          vaultSvc,
		Notifier:       notifier,
		ScopeExtractor: auth.ScopeFromContext,
	})
	if err != nil {
		t.Fatalf("testhub: init notification service: %v", err)
	}

	gwServer, err := gateway.NewServer(gateway.ServerConfig{
		Pool:    appPool,
		Broker:  broker,
		Flusher: flusher,
		Logger:  logger,
		HTTPAuthenticator: func(r *http.Request) (db.Scope, error) {
			return authenticateHTTPViaJWT(r, jwtMgr, appPool)
		},
	})
	if err != nil {
		t.Fatalf("testhub: init gateway server: %v", err)
	}

	reap, err := reaper.New(
		sysPool,
		reaper.WithInterval(time.Minute),
		reaper.WithLogger(logger),
	)
	if err != nil {
		t.Fatalf("testhub: init reaper: %v", err)
	}
	if opts.RunStartupReconcile {
		if _, err := reap.ReconcileOnce(ctx); err != nil {
			t.Fatalf("testhub: startup reconcile: %v", err)
		}
	}

	// Storage: the desktop Files view uploads/downloads through these real
	// RPCs, and the local backend serves the presigned bytes from /objects.
	signingSecret := make([]byte, 32)
	if _, err := rand.Read(signingSecret); err != nil {
		t.Fatalf("testhub: storage signing secret: %v", err)
	}
	localBackend, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       publicURL,
		SigningSecret: signingSecret,
	})
	if err != nil {
		t.Fatalf("testhub: init local storage backend: %v", err)
	}
	storageSvc, err := storage.NewService(storage.ServiceConfig{
		Pool:        appPool,
		Backend:     localBackend,
		BackendType: "local",
		ScopeResolver: func(ctx context.Context) (db.Scope, error) {
			scope, ok := auth.ScopeFromContext(ctx)
			if !ok {
				return db.Scope{}, errors.New("missing authenticated scope")
			}
			return scope, nil
		},
		WorkspaceQuotaBytes: 64 << 20,
	})
	if err != nil {
		t.Fatalf("testhub: init storage service: %v", err)
	}

	// Read-only A2A monitoring needs the DelegationService
	// mounted on the public plane. A nil ticket issuer keeps issuance disabled,
	// which is exactly what a read-only fixture needs.
	delegationSvc, err := delegation.NewDelegationService(appPool, nil)
	if err != nil {
		t.Fatalf("testhub: init delegation service: %v", err)
	}

	dualPlane, err := gateway.NewDualPlaneServer(
		gateway.DualPlaneConfig{
			AllowInsecurePublicHTTP: true,
			RateLimitRPS:            1000,
			RateLimitBurst:          1000,
		},
		gateway.ServerDeps{
			AuthService:         authSvc,
			AdminService:        adminSvc,
			EnrollmentService:   enrollmentSvc,
			VaultService:        vaultHandler,
			StorageService:      storageSvc,
			LocalStorageHandler: localBackend,
			HubControlService:   gwServer,
			CheckpointService:   gwServer,
			ApprovalService:     approvalSvc,
			NotificationService: notificationSvc,
			TaskBoardService:    boardSvc,
			TaggingService:      tagAPI,
			TaskGraphService:    taskboard.NewTaskGraphHandler(taskGraphSvc),
			DelegationService:   delegationSvc,
			GatewayServer:       gwServer,
			WebFS:               web.Assets,
			Interceptors:        []connect.Interceptor{authInterceptor},
		},
	)
	if err != nil {
		t.Fatalf("testhub: init dual-plane server: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	go flusher.Start(runCtx)
	go func() {
		if err := reap.Start(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("reaper exited", slog.Any("error", err))
		}
	}()

	publicUnstarted.Config.Handler = dualPlane.PublicHandler()
	publicUnstarted.Start()
	public := publicUnstarted
	internal := httptest.NewServer(dualPlane.InternalHandler())

	hub := &Hub{
		PublicURL:              publicURL,
		InternalURL:            internal.URL,
		SysPool:                sysPool,
		AppPool:                appPool,
		Bootstrap:              bootstrap,
		OwnerEmail:             email,
		OwnerPassword:          password,
		AgentID:                agentID,
		SecondUserID:           secondUserID,
		SecondUserEmail:        secondUserEmail,
		SecondUserPassword:     secondUserPassword,
		SecondUserRole:         "member",
		WorkspaceAdminUserID:   workspaceAdminID,
		WorkspaceAdminEmail:    workspaceAdminEmail,
		WorkspaceAdminPassword: workspaceAdminPassword,
		DeviceID:               deviceID,
		GlobalSecretID:         secretMeta.ID,
		WorkspaceSecretID:      workspaceSecret.ID,
		SecretProviderID:       secretProviderID,
		NotificationChannelID:  channelID,
		UsageSessionID:         usageSessionID,
		UsageMessageID:         usageMessageID,
		UsageDelegationID:      usageDelegationID,
		UsageSnapshotID:        usageSnapshotID,
		UsageSnapshotStart:     usageSnapshotStart,
		UsageSnapshotEnd:       usageSnapshotEnd,
		MemoryVerifiedID:       memoryVerifiedID,
		MemoryUnverifiedID:     memoryUnverifiedID,
		MemoryGlobalID:         memoryGlobalID,
		Broker:                 broker,
		Flusher:                flusher,
		Reaper:                 reap,
		public:                 public,
		internal:               internal,
		cancel:                 cancel,
	}

	t.Cleanup(func() {
		public.Close()
		internal.Close()
		cancel()
		broker.Close()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := flusher.Shutdown(shutdownCtx); err != nil {
			t.Logf("testhub: flusher shutdown: %v", err)
		}

		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanCancel()
		if err := db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM memories WHERE id = $1`, memoryGlobalID)
			_, _ = tx.Exec(ctx, `DELETE FROM notification_channels WHERE id = $1`, channelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, secretProviderID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, workspaceSecret.ID)
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, bootstrap.WorkspaceID)
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, secretMeta.ID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, bootstrap.UserID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1::uuid[])`, []uuid.UUID{bootstrap.UserID, secondUserID, workspaceAdminID})
			return nil
		}); err != nil {
			t.Logf("testhub: cleanup fixtures: %v", err)
		}
	})

	return hub
}

// e2eNotifier simulates notification delivery. It performs no network I/O and
// reports failure deterministically for URLs whose host is fail.invalid, so the
// UI can exercise both the delivered and error surfaces.
//
// Test sends go through the real notification.Notifier delivery wrapper (with a
// simulated sender), so they persist the same durable notification_deliveries
// row as a production dispatch. Batch dispatch stays a no-op.
type e2eNotifier struct {
	recorder notification.DeliveryRecorder
}

func (e2eNotifier) DispatchApprovalBatchAsync(context.Context, notification.ApprovalNotification) {}

func e2eDeliveryError(ch notification.ChannelRecord) error {
	var cfg map[string]any
	if len(ch.ConfigJSON) > 0 {
		_ = json.Unmarshal(ch.ConfigJSON, &cfg)
	}
	for _, key := range []string{"url", "endpoint", "webhook_url", "server_url", "api_base_url"} {
		raw, ok := cfg[key].(string)
		if ok && strings.Contains(raw, "fail.invalid") {
			return errors.New("e2e notifier: configured destination is unreachable")
		}
	}
	return nil
}

func (e2eNotifier) SendToChannel(_ context.Context, ch notification.ChannelRecord, _ []byte, _ notification.NotificationPayload) error {
	return e2eDeliveryError(ch)
}

// e2eChannelSender is the simulated transport behind the real delivery wrapper.
type e2eChannelSender struct{}

func (e2eChannelSender) Send(_ context.Context, ch notification.ChannelRecord, _ []byte, _ notification.NotificationPayload) error {
	return e2eDeliveryError(ch)
}

func (n e2eNotifier) SendTestToChannel(ctx context.Context, ch notification.ChannelRecord, secret []byte, payload notification.NotificationPayload) error {
	senders := map[authv1.NotificationChannelType]notification.ChannelSender{}
	for _, channelType := range []authv1.NotificationChannelType{
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM,
		authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL,
	} {
		senders[channelType] = e2eChannelSender{}
	}
	notifier := notification.NewNotifier(notification.NotifierConfig{
		Senders:  senders,
		Recorder: n.recorder,
	})
	return notifier.SendTestToChannel(ctx, ch, secret, payload)
}

// testEmbedder is a deterministic in-process embedder for admin re-embed and
// hybrid-search tests. It binds every result to the seeded e2e model.
type testEmbedder struct {
	modelID   uuid.UUID
	modelCode string
}

func (e testEmbedder) Embed(_ context.Context, texts []string) (memory.EmbeddingResult, error) {
	// A deterministic outage lets the browser and the desktop prove the
	// text-fallback surface. Both sentinels are supported because the web and
	// desktop gates spell the outage differently.
	for _, text := range texts {
		lower := strings.ToLower(text)
		if strings.Contains(lower, "force_embedding_failure") || strings.Contains(lower, "force-text-fallback") {
			return memory.EmbeddingResult{}, errors.New("e2e embedder: simulated provider outage")
		}
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, memory.EmbeddingDimensions)
		vectors[i][0] = 0.01
	}
	return memory.EmbeddingResult{
		Vectors:   vectors,
		ModelID:   e.modelID,
		ModelCode: e.modelCode,
	}, nil
}

// Binding reports the seeded catalog model so re-embed can detect rotation.
func (e testEmbedder) Binding(context.Context) (uuid.UUID, string, error) {
	return e.modelID, e.modelCode, nil
}

type batchWakeupPublisher struct {
	broker *gateway.Broker
}

// PublishBatchWakeup mirrors cmd/agent-hub/wakeup.go: HTTP SSE subscribers get an
// approval_resolved delta while Connect stream subscribers get the status resume.
func (p batchWakeupPublisher) PublishBatchWakeup(_ context.Context, ev approval.BatchWakeupEvent) error {
	if p.broker == nil {
		return nil
	}
	approvals := make([]json.RawMessage, 0, len(ev.Approvals))
	for _, item := range ev.Approvals {
		if item == nil {
			continue
		}
		raw, err := protojson.Marshal(item)
		if err != nil {
			return fmt.Errorf("marshal approval %s: %w", item.GetId(), err)
		}
		approvals = append(approvals, raw)
	}
	payload, err := json.Marshal(struct {
		Type            string            `json:"type"`
		WorkspaceID     string            `json:"workspace_id"`
		SessionID       string            `json:"session_id"`
		ApprovalBatchID string            `json:"approval_batch_id,omitempty"`
		Approvals       []json.RawMessage `json:"approvals,omitempty"`
		ResolvedAt      string            `json:"resolved_at"`
	}{
		Type:            "approval_resolved",
		WorkspaceID:     ev.WorkspaceID.String(),
		SessionID:       ev.SessionID.String(),
		ApprovalBatchID: ev.ApprovalBatchID.String(),
		Approvals:       approvals,
		ResolvedAt:      ev.ResolvedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	if _, err := p.broker.Publish(protocol.SessionTopic(ev.SessionID.String()), protocol.SSEKindDelta, payload, nil); err != nil {
		return err
	}
	_, err = p.broker.PublishSessionStatus(ev.SessionID.String(), &hubv1.SessionStatusEvent{
		PreviousStatus: hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL,
		NewStatus:      hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
		Reason:         "approval_batch_resolved",
	})
	return err
}

func authenticateHTTPViaJWT(r *http.Request, jwtMgr *auth.JWTManager, pool *pgxpool.Pool) (db.Scope, error) {
	hdr := strings.TrimSpace(r.Header.Get(auth.HeaderAuthorization))
	if len(hdr) <= 7 || !strings.EqualFold(hdr[:7], "Bearer ") {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
	}
	tok := strings.TrimSpace(hdr[7:])
	if tok == "" {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("empty bearer token"))
	}

	var wsID *uuid.UUID
	if rawWS := strings.TrimSpace(r.Header.Get(auth.HeaderWorkspaceID)); rawWS != "" {
		parsed, err := uuid.Parse(rawWS)
		if err != nil || parsed == uuid.Nil {
			return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid X-Workspace-Id header"))
		}
		wsID = &parsed
	}

	claims, err := jwtMgr.VerifyAccessToken(tok)
	if err != nil {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired access token"))
	}

	var authErr error
	txErr := db.WithSystemTx(r.Context(), pool, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var tokenVer int32
		if err := tx.QueryRow(ctx, `SELECT status, token_version FROM users WHERE id = $1`, claims.UserID).Scan(&status, &tokenVer); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("user not found"))
				return nil
			}
			return err
		}
		if status != "active" {
			authErr = connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
			return nil
		}
		if tokenVer != claims.UserTokenVersion {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("access token version revoked"))
			return nil
		}
		if claims.DeviceID != nil {
			var devStatus string
			var devVer int32
			if err := tx.QueryRow(ctx, `SELECT status, auth_token_version FROM devices WHERE id = $1`, *claims.DeviceID).Scan(&devStatus, &devVer); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
					return nil
				}
				return err
			}
			if devStatus == "revoked" || devVer != claims.DeviceTokenVersion {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token revoked"))
				return nil
			}
		}
		return nil
	})
	if txErr != nil {
		return db.Scope{}, connect.NewError(connect.CodeInternal, txErr)
	}
	if authErr != nil {
		return db.Scope{}, authErr
	}

	uid := claims.UserID
	return db.Scope{
		UserID:      &uid,
		WorkspaceID: wsID,
	}, nil
}

// loopbackPublicURL rewrites an httptest 127.0.0.1/[::1] origin to localhost.
// WebAuthn RP IDs must be domain names, and Chromium treats localhost as a
// secure context even over plain HTTP.
func loopbackPublicURL(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("testhub: parse listener URL: %v", err)
	}
	switch parsed.Hostname() {
	case "127.0.0.1", "::1":
		parsed.Host = "localhost:" + parsed.Port()
	}
	return parsed.String()
}
