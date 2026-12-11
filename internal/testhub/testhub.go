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
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/catalog"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
	"github.com/devcxl/agent-mesh/internal/hub/reaper"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
	"github.com/devcxl/agent-mesh/internal/hub/tagging"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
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
	// EnableStorage mounts the local-filesystem StorageService and /objects
	// upload/download endpoints on the public plane. Objects live in a temp dir
	// that is removed with the test.
	EnableStorage bool
	// StorageQuotaBytes sets the storage quota for the test workspace. Zero
	// keeps the production default (unlimited).
	StorageQuotaBytes int64
	// EnablePasskey configures WebAuthn for the test origin. The RP ID is derived
	// from the public listener; the browser must reach it as localhost so the RP
	// ID is a registrable domain suffix (IP literals are rejected by Chromium).
	EnablePasskey bool
	// PasskeyRPName is the WebAuthn display name; empty uses "Agent Mesh".
	PasskeyRPName string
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
		_, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, $3, $4, true)`,
			agentID, bootstrap.WorkspaceID, "e2e-agent", modelID)
		return err
	}); err != nil {
		t.Fatalf("testhub: seed agent fixtures: %v", err)
	}

	// Start the public listener before the service graph so locally hosted
	// storage can sign URLs for the real origin (the port is only known after
	// the listener binds). The proxy handler is replaced after construction.
	publicHandler := &atomic.Value{}
	publicHandler.Store(http.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "hub is starting", http.StatusServiceUnavailable)
	})))
	public := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicHandler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	public.Start()

	publicURL := public.URL
	if opts.EnablePasskey {
		// Chromium rejects IP-literal RP IDs, so the browser-visible origin must
		// be localhost even though httptest binds 127.0.0.1.
		publicURL = loopbackPublicURL(t, public.URL)
	}

	var storageHandler http.Handler
	var storageSvc hubv1connect.StorageServiceHandler
	if opts.EnableStorage {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			t.Fatalf("testhub: generate storage signing secret: %v", err)
		}
		backend, err := storage.NewLocalBackend(storage.LocalConfig{
			RootDir:       t.TempDir(),
			BaseURL:       publicURL,
			SigningSecret: secret,
		})
		if err != nil {
			t.Fatalf("testhub: init local storage backend: %v", err)
		}
		service, err := storage.NewService(storage.ServiceConfig{
			Pool:                appPool,
			Backend:             backend,
			BackendType:         "local",
			WorkspaceQuotaBytes: opts.StorageQuotaBytes,
			ScopeResolver: func(ctx context.Context) (db.Scope, error) {
				scope, ok := auth.ScopeFromContext(ctx)
				if !ok {
					return db.Scope{}, errors.New("missing authenticated scope")
				}
				return scope, nil
			},
		})
		if err != nil {
			t.Fatalf("testhub: init storage service: %v", err)
		}
		storageSvc = service
		storageHandler = backend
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

	kek := make([]byte, vault.KEKSize)
	if _, err := rand.Read(kek); err != nil {
		t.Fatalf("testhub: generate vault KEK: %v", err)
	}
	keyring, err := vault.NewKeyring("v1", kek)
	if err != nil {
		t.Fatalf("testhub: init vault keyring: %v", err)
	}
	catalogSvc, err := catalog.NewService(appPool, catalog.WithScopeExtractor(auth.ScopeFromContext))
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

	boardPublisher := orchestrator.NewInMemoryBoardEventPublisher(0)

	// Tag review (#20) and the task graph (#22) are public RPC surfaces the
	// desktop exercises directly; wire the real Hub implementations so the
	// in-process Hub matches cmd/agent-hub instead of answering Unimplemented.
	depsSvc, err := orchestrator.NewDepsService(
		appPool,
		orchestrator.WithDepsEventPublisher(boardPublisher),
	)
	if err != nil {
		t.Fatalf("testhub: init deps service: %v", err)
	}
	boardOpts := []orchestrator.BoardServiceOption{
		orchestrator.WithBoardEventPublisher(boardPublisher),
	}
	if opts.EnableTaskDispatch {
		// Gate start on dependencies and route to an eligible device exactly like
		// cmd/agent-hub; without it StartTaskSession skips PrepareTaskStart and
		// claims the caller's device.
		boardOpts = append(boardOpts, orchestrator.WithBoardDependencyService(depsSvc))
	}
	boardSvc, err := orchestrator.NewBoardService(appPool, boardOpts...)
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

	broker := gateway.NewBroker(gateway.BrokerConfig{})
	flusher, err := gateway.NewFlusher(gateway.FlusherConfig{
		Pool:   appPool,
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("testhub: init flusher: %v", err)
	}

	approvalSvc, err := approval.NewService(approval.ServiceConfig{
		Pool:            appPool,
		Vault:           vaultSvc,
		ScopeExtractor:  auth.ScopeFromContext,
		WakeupPublisher: batchWakeupPublisher{broker: broker},
	})
	if err != nil {
		t.Fatalf("testhub: init approval service: %v", err)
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

	dualPlane, err := gateway.NewDualPlaneServer(
		gateway.DualPlaneConfig{
			AllowInsecurePublicHTTP: true,
			RateLimitRPS:            1000,
			RateLimitBurst:          1000,
		},
		gateway.ServerDeps{
			AuthService:                authSvc,
			StorageService:             storageSvc,
			LocalStorageHandler:        storageHandler,
			VaultService:               vaultHandler,
			HubControlService:          gwServer,
			CheckpointService:          gwServer,
			ApprovalService:            approvalSvc,
			NotificationChannelService: approvalSvc,
			TaskBoardService:           boardSvc,
			TaggingService:             tagAPI,
			TaskGraphService:           orchestrator.NewTaskGraphHandler(depsSvc),
			GatewayServer:              gwServer,
			WebFS:                      web.Assets,
			Interceptors:               []connect.Interceptor{authInterceptor},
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

	publicHandler.Store(dualPlane.PublicHandler())
	internal := httptest.NewServer(dualPlane.InternalHandler())

	hub := &Hub{
		PublicURL:     publicURL,
		InternalURL:   internal.URL,
		SysPool:       sysPool,
		AppPool:       appPool,
		Bootstrap:     bootstrap,
		OwnerEmail:    email,
		OwnerPassword: password,
		AgentID:       agentID,
		Broker:        broker,
		Flusher:       flusher,
		Reaper:        reap,
		public:        public,
		internal:      internal,
		cancel:        cancel,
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
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, bootstrap.WorkspaceID)
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE owner_user_id = $1`, bootstrap.UserID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, bootstrap.UserID)
			return nil
		}); err != nil {
			t.Logf("testhub: cleanup fixtures: %v", err)
		}
	})

	return hub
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
