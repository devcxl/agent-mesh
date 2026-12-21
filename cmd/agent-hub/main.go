package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/admin"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/auth/oidcprovider"
	"github.com/devcxl/agent-mesh/internal/hub/builtin"
	"github.com/devcxl/agent-mesh/internal/hub/delegation"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/hub/llmgw"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
	"github.com/devcxl/agent-mesh/internal/hub/reaper"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
	"github.com/devcxl/agent-mesh/internal/hub/tagging"
	"github.com/devcxl/agent-mesh/internal/hub/taskboard"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/hub/wgrelay"
	"github.com/devcxl/agent-mesh/internal/hub/wss"
	"github.com/devcxl/agent-mesh/internal/protocol"
	"github.com/devcxl/agent-mesh/web"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// version is set at build time with -ldflags "-X main.version=<version>";
// release builds inject the git tag.
var version = "dev"

// buildVersion prefers the ldflags version, then the module version recorded by
// debug.ReadBuildInfo, then "dev". It is shared by the version subcommand and
// the telemetry resource so both report the same build.
func buildVersion() string {
	if v := strings.TrimSpace(version); v != "" && v != "dev" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// Compile-time proof that the gateway broker satisfies the orchestrator board
// publisher contract used by TaskGraphService/BoardService.
var _ taskboard.BoardEventPublisher = (*gateway.BoardEventPublisher)(nil)

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "bootstrap":
			if err := runBootstrap(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		case "migrate":
			if err := runMigrate(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		case "doctor":
			if err := runDoctor(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		case "vault":
			if err := runVault(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		case "serve":
			args = args[1:]
		case "version", "--version":
			fmt.Fprintln(stdout, buildVersion())
			return 0
		case "help", "-h", "--help":
			printUsage(stdout)
			return 0
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
				printUsage(stderr)
				return 2
			}
		}
	}

	if err := runServe(ctx, args, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `agent-hub - Agent-Mesh Hub Control Plane & WireGuard Relay

Usage:
  agent-hub [serve] [flags]
  agent-hub migrate [up|status|version] [flags]
  agent-hub bootstrap [flags]
  agent-hub doctor [flags]
  agent-hub vault rotate-kek [flags]
  agent-hub version

Subcommands:
  serve                Start the Hub dual-plane ConnectRPC/SSE gateway, reaper, and wgrelay
  migrate              Apply or inspect embedded PostgreSQL schema migrations
  bootstrap            Idempotently seed initial owner, personal workspace, 5-column board, and enrollment token
  doctor               Verify Hub configuration, secrets, database schema, storage, and WireGuard tools
  vault rotate-kek     Re-encrypt all vault secrets under the configured primary KEK
  version              Print the build version

vault rotate-kek requires a database role allowed to write secrets (migration/system
role) and both KEKs in the environment:
  AGENT_MESH_VAULT_KEK=<new 32-byte key>           (hex or base64)
  AGENT_MESH_VAULT_KEK_VERSION=v2
  AGENT_MESH_VAULT_KEK_PREVIOUS=<old 32-byte key>
  AGENT_MESH_VAULT_KEK_PREVIOUS_VERSION=v1
Run with --dry-run first, then without. Keep the previous KEK configured until a
rotation pass reports RotatedCount=0. Without the previous KEK every still-encrypted
row fails to decrypt and the command exits non-zero.
`)
}

func runBootstrap(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbURL           string
		email           string
		name            string
		password        string
		wsName          string
		ttl             time.Duration
		aclRole         string
		note            string
		forceToken      bool
		jsonOut         bool
		defaultAgentMod string
	)

	fs.StringVar(&dbURL, "db-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL")
	fs.StringVar(&email, "owner-email", "", "Initial owner email")
	fs.StringVar(&name, "owner-name", "", "Initial owner display name")
	fs.StringVar(&password, "owner-password", "", "Initial owner password (generated if omitted)")
	fs.StringVar(&wsName, "workspace-name", "", "Initial personal workspace name")
	fs.DurationVar(&ttl, "ttl", 24*time.Hour, "Initial enrollment token TTL")
	fs.StringVar(&aclRole, "acl-role", "owner_device", "Enrollment ACL role")
	fs.StringVar(&note, "note", "", "Enrollment token note")
	fs.BoolVar(&forceToken, "force-new-token", false, "Mint a new enrollment token even if one is active")
	fs.StringVar(&defaultAgentMod, "default-agent-model", "", "Seed a default workspace agent with this model UUID or unique enabled model_code")
	fs.BoolVar(&jsonOut, "json", false, "Output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(dbURL) == "" {
		return errors.New("--db-url or DATABASE_URL is required")
	}

	pool, err := db.NewPool(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	res, err := auth.Bootstrap(ctx, pool, auth.BootstrapOptions{
		OwnerEmail:              email,
		OwnerDisplayName:        name,
		OwnerPassword:           password,
		WorkspaceName:           wsName,
		EnrollmentTTL:           ttl,
		EnrollmentACLRole:       aclRole,
		EnrollmentNote:          note,
		ForceNewEnrollmentToken: forceToken,
		DefaultAgentModel:       defaultAgentMod,
	})
	if err != nil {
		return err
	}
	// Seed the global builtin catalog in its own system transaction so a
	// freshly bootstrapped Hub can authorize builtin tools immediately and
	// fail closed instead of rejecting every call.
	if err := builtin.SyncGlobalCatalog(ctx, pool); err != nil {
		return fmt.Errorf("sync builtin tool catalog: %w", err)
	}

	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	fmt.Fprintf(stdout, "Bootstrap completed:\n")
	fmt.Fprintf(stdout, "  User ID:            %s (%s, created=%v)\n", res.UserID, res.UserEmail, res.CreatedUser)
	fmt.Fprintf(stdout, "  Workspace ID:       %s (%s, created=%v)\n", res.WorkspaceID, res.WorkspaceName, res.CreatedWorkspace)
	fmt.Fprintf(stdout, "  Board ID:           %s\n", res.BoardID)
	if res.DefaultAgentID != uuid.Nil {
		fmt.Fprintf(stdout, "  Default Agent ID:   %s (created=%v)\n", res.DefaultAgentID, res.CreatedDefaultAgent)
	}
	fmt.Fprintf(stdout, "  Enrollment ID:      %s (expires=%s, created=%v)\n", res.EnrollmentTokenID, res.EnrollmentExpiresAt.Format(time.RFC3339), res.CreatedEnrollment)
	if res.EnrollmentToken != "" {
		fmt.Fprintf(stdout, "  Enrollment Token:   %s\n", res.EnrollmentToken)
	}
	if res.GeneratedPassword != "" {
		fmt.Fprintf(stdout, "  Generated Password: %s\n", res.GeneratedPassword)
	}
	return nil
}

func runVault(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("vault", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if len(args) == 0 {
		fs.Usage()
		return errors.New("vault requires a subcommand (rotate-kek)")
	}
	sub := args[0]
	if sub != "rotate-kek" {
		return fmt.Errorf("unknown vault subcommand %q (want rotate-kek)", sub)
	}

	var (
		dbURL  string
		target string
		dryRun bool
		limit  int
	)
	fs.StringVar(&dbURL, "db-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL")
	fs.StringVar(&target, "target-version", "", "Target key version (must equal the primary KEK version; default primary)")
	fs.BoolVar(&dryRun, "dry-run", false, "Verify decryption/re-encryption without committing updates")
	fs.IntVar(&limit, "limit", 0, "Maximum secrets to rotate in one pass (0 = all)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if strings.TrimSpace(dbURL) == "" {
		return errors.New("--db-url or DATABASE_URL is required")
	}

	keyring, err := vault.LoadKeyringFromEnv()
	if err != nil {
		return fmt.Errorf("load vault keyring: %w", err)
	}
	if len(keyring.PreviousVersions()) == 0 {
		fmt.Fprintf(stderr, "warning: no previous KEK configured; only secrets already on %q can rotate safely\n", keyring.PrimaryVersion())
	}

	pool, err := db.NewPool(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	svc, err := vault.NewService(pool, keyring)
	if err != nil {
		return fmt.Errorf("init vault service: %w", err)
	}
	report, err := svc.RotateKEKWithOptions(ctx, vault.RotationOptions{
		TargetKeyVersion: target,
		Limit:            limit,
		DryRun:           dryRun,
	})
	if err != nil {
		return fmt.Errorf("rotate KEK: %w", err)
	}

	mode := "committed"
	if report.DryRun {
		mode = "dry-run (rolled back)"
	}
	fmt.Fprintf(stdout, "KEK rotation %s:\n", mode)
	fmt.Fprintf(stdout, "  Target key version: %s\n", report.TargetKeyVersion)
	fmt.Fprintf(stdout, "  Secrets scanned:    %d\n", report.ScannedCount)
	fmt.Fprintf(stdout, "  Secrets rotated:    %d\n", report.RotatedCount)
	if !report.DryRun && report.RotatedCount > 0 {
		fmt.Fprintln(stdout, "Re-run until RotatedCount is 0, then remove the previous KEK from the environment.")
	}
	return nil
}

func runServe(ctx context.Context, args []string, stderr io.Writer) error {
	cfg := LoadConfigFromEnv()

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.DatabaseURL, "db-url", cfg.DatabaseURL, "PostgreSQL connection URL")
	fs.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "Internal WireGuard plane listen address")
	fs.StringVar(&cfg.PublicAddr, "public-addr", cfg.PublicAddr, "Public HTTPS/HTTP listen address")
	fs.BoolVar(&cfg.AllowInsecurePublicHTTP, "allow-insecure-http", cfg.AllowInsecurePublicHTTP, "Allow plain HTTP on public plane (dev/test only)")
	fs.BoolVar(&cfg.WGEnabled, "wg-enabled", cfg.WGEnabled, "Enable kernel WireGuard peer replay and handshake polling")
	fs.BoolVar(&cfg.AutoMigrate, "auto-migrate", cfg.AutoMigrate, "Apply embedded database migrations before starting")
	fs.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "Log level (debug|info|warn|error)")
	fs.DurationVar(&cfg.QueueDispatchInterval, "queue-dispatch-interval", cfg.QueueDispatchInterval, "Offline queued-session dispatch interval (0 disables)")
	fs.DurationVar(&cfg.UsageSnapshotSweepInterval, "usage-snapshot-sweep-interval", cfg.UsageSnapshotSweepInterval, "Idle-workspace usage-period snapshot sweep interval (0 disables)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := cfg.ValidateServe(); err != nil {
		return err
	}
	if err := validatePublicListenerConfig(cfg); err != nil {
		return err
	}

	logLevel, err := parseSlogLevel(cfg.LogLevel)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: logLevel}))
	for _, w := range cfg.ParseWarnings {
		logger.Warn("environment variable parse warning", slog.String("warning", w))
	}

	// Pre-validate Vault KEK, Storage, and VAPID before opening or mutating DB state.
	keyring, err := vault.LoadKeyringFromEnv()
	if err != nil {
		return fmt.Errorf("load vault keyring: %w", err)
	}
	storageBackend, localHandler, err := buildStorageBackend(cfg)
	if err != nil {
		return fmt.Errorf("init storage backend: %w", err)
	}
	var webPushVAPID *notification.VAPIDKeyPair
	if cfg.VAPIDPrivateKey != "" {
		webPushVAPID, err = notification.ParseVAPIDKeyPair(cfg.VAPIDPublicKey, cfg.VAPIDPrivateKey)
		if err != nil {
			return fmt.Errorf("load Web Push VAPID key: %w", err)
		}
	} else if cfg.VAPIDAllowEphemeral {
		webPushVAPID, err = notification.GenerateVAPIDKeyPair()
		if err != nil {
			return fmt.Errorf("generate ephemeral Web Push VAPID key: %w", err)
		}
		logger.Warn("web push is using an ephemeral VAPID key; existing subscriptions break on restart",
			slog.String("hint", "set AGENT_MESH_VAPID_PRIVATE_KEY"))
	}

	provider, logger, err := initTelemetry(ctx, "agent-hub", logger)
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}
	defer shutdownTelemetry(provider, logger)
	instruments := provider.Instruments()
	tracer := provider.Tracer("github.com/devcxl/agent-mesh/cmd/agent-hub")

	if cfg.AutoMigrate {
		ver, applied, merr := applyEmbeddedMigrations(ctx, cfg.DatabaseURL)
		if merr != nil {
			return fmt.Errorf("auto-migrate: %w", merr)
		}
		logger.Info("embedded database migrations checked", slog.Int64("schema_version", ver), slog.Int("applied", applied))
	}

	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	// DB-backed queue gauges (tagging/memory/delegation/session queues). The
	// collector is fail-open: scrape errors are logged, never fatal.
	queueMetrics := newQueueDepthCollector(pool, instruments, logger)
	queueMetrics.interval = cfg.QueueMetricsInterval

	// 0. Seed the global builtin tool catalog before serving. authorizeBuiltinToolTx
	// is fail-closed for unknown builtin keys, so without this every builtin
	// execution is denied on a fresh deployment.
	if err := builtin.SyncGlobalCatalog(ctx, pool); err != nil {
		return fmt.Errorf("sync builtin tool catalog: %w", err)
	}

	// 1. Initialize Reaper & run synchronous startup reconciliation before serving traffic.
	// postReconcile is populated once the board/approval services exist (below);
	// the startup pass runs before that and the periodic passes pick up any
	// terminal sessions the SQL convergence already transitioned.
	var postReconcile func(context.Context)
	reap, err := reaper.New(
		pool,
		reaper.WithInterval(cfg.ReaperInterval),
		reaper.WithLimit(cfg.ReaperLimit),
		reaper.WithLeaseGraceSeconds(cfg.ReaperLeaseGraceSeconds),
		reaper.WithLogger(logger),
		reaper.WithTracer(tracer),
		reaper.WithOnReconcile(func(ctx context.Context, stats reaper.ReconcileStats) {
			// execution_lifecycle_converge clears expired session/worktree
			// leases; expose the converged count as the lease-expiry signal.
			instruments.RecordLeaseExpirations(ctx, "session", "reconcile", int64(stats.SessionsReconciled))
			if postReconcile != nil {
				postReconcile(ctx)
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("init reaper: %w", err)
	}
	if _, err := reap.ReconcileOnce(ctx); err != nil {
		return fmt.Errorf("startup reconciliation failed: %w", err)
	}

	// 2. Initialize Auth JWTManager, AuthService, and ConnectInterceptor.
	jwtMgr, err := auth.NewJWTManager([]byte(cfg.JWTSigningKey), auth.WithIssuer(cfg.JWTIssuer))
	if err != nil {
		return fmt.Errorf("init jwt manager: %w", err)
	}
	authOpts := make([]auth.ServiceOption, 0, 2)
	if cfg.OIDC.Enabled() {
		oidcVerifier, err := oidcprovider.NewOIDCProviderVerifier(ctx, cfg.OIDC)
		if err != nil {
			return fmt.Errorf("init oidc verifier: %w", err)
		}
		authOpts = append(authOpts, auth.WithOIDCVerifier(oidcVerifier))
		// Only non-secret identifiers are logged.
		logger.Info("OIDC login enabled", "issuer", cfg.OIDC.Issuer, "provider_alias", oidcVerifier.ProviderAlias())
	}
	if passkeyOpt := passkeyServiceOption(cfg, pool, logger); passkeyOpt != nil {
		authOpts = append(authOpts, passkeyOpt)
	}
	authSvc, err := auth.NewService(pool, jwtMgr, authOpts...)
	if err != nil {
		return fmt.Errorf("init auth service: %w", err)
	}
	// Idle workspaces never hit settlement/preflight rollover, so a bounded
	// background sweep captures their closed budget period before history can
	// be lost. A zero interval disables it entirely.
	var usageSnapshotSweeper *admin.UsageSnapshotSweeper
	if cfg.UsageSnapshotSweepInterval > 0 {
		usageSnapshotSweeper, err = admin.NewUsageSnapshotSweeper(pool, admin.UsageSnapshotSweeperConfig{
			Interval: cfg.UsageSnapshotSweepInterval,
			Logger:   logger,
		})
		if err != nil {
			return fmt.Errorf("init usage snapshot sweeper: %w", err)
		}
	}
	if cfg.AllowLoopbackDeviceAuth {
		logger.Warn("loopback device authentication enabled; this bypasses WireGuard peer-IP binding and must not be used on a reachable Hub")
	}
	authInterceptor, err := auth.NewConnectInterceptor(pool, jwtMgr, auth.InterceptorConfig{
		AllowLoopbackDeviceAuth: cfg.AllowLoopbackDeviceAuth,
	})
	if err != nil {
		return fmt.Errorf("init auth interceptor: %w", err)
	}

	// 3. Initialize Vault & Model Catalog (wired to auth.ScopeFromContext).
	catalogSvc, err := modelcatalog.NewService(pool, modelcatalog.WithScopeExtractor(auth.ScopeFromContext))
	if err != nil {
		return fmt.Errorf("init catalog service: %w", err)
	}
	vaultSvc, err := vault.NewService(
		pool,
		keyring,
		vault.WithCatalog(catalogSvc),
		vault.WithScopeExtractor(auth.ScopeFromContext),
	)
	if err != nil {
		return fmt.Errorf("init vault service: %w", err)
	}
	vaultHandler := vault.NewVaultServiceHandler(vaultSvc, catalogSvc)

	// The embedding pipeline is shared by admin search, the memory_search
	// builtin, and the extraction worker. Construction is lazy: an unavailable
	// provider or empty catalog never blocks startup.
	memoryEmbedder := buildMemoryEmbedder(cfg, catalogSvc, vaultSvc, logger)
	adminSvc, err := admin.NewService(pool,
		admin.WithMemoryRetriever(memory.NewRetriever(0)),
		admin.WithEmbedder(memoryEmbedder),
	)
	if err != nil {
		return fmt.Errorf("init admin service: %w", err)
	}

	// 4. Initialize StorageService (backend pre-validated before DB pool init).
	storageSvc, err := storage.NewService(storage.ServiceConfig{
		Pool:        pool,
		Backend:     storageBackend,
		BackendType: cfg.StorageBackend,
		ScopeResolver: func(ctx context.Context) (db.Scope, error) {
			s, ok := auth.ScopeFromContext(ctx)
			if !ok {
				return db.Scope{}, errors.New("missing authenticated scope")
			}
			return s, nil
		},
	})
	if err != nil {
		return fmt.Errorf("init storage service: %w", err)
	}
	var storageGC *storage.GarbageCollector
	if cfg.StorageGCInterval > 0 {
		storageGC, err = storage.NewGarbageCollector(storage.GCConfig{
			Pool:        pool,
			Backend:     storageBackend,
			BackendType: cfg.StorageBackend,
			GracePeriod: storage.DefaultGCGracePeriod,
			Interval:    cfg.StorageGCInterval,
			Logger:      logger,
		})
		if err != nil {
			return fmt.Errorf("init storage gc: %w", err)
		}
	}

	// 5. Initialize the LLM gateway, task board, and builtin tool executor.
	// Attachment bytes are resolved from object storage inside the authenticated
	// session workspace so multimodal turns (images/PDFs) reach the provider.
	attachmentLoader, err := storage.NewAttachmentLoader(storage.AttachmentLoaderConfig{
		Pool:        pool,
		Backend:     storageBackend,
		BackendType: cfg.StorageBackend,
	})
	if err != nil {
		return fmt.Errorf("init attachment loader: %w", err)
	}
	llmGw, err := llmgw.NewService(pool, vaultSvc,
		llmgw.WithScopeExtractor(auth.ScopeFromContext),
		llmgw.WithAttachmentLoader(attachmentLoader),
	)
	if err != nil {
		return fmt.Errorf("init llm gateway: %w", err)
	}
	// The board broker is shared by the gateway SSE handlers and the
	// orchestrator services, so every board delta (task upsert, dependency,
	// review) travels one fan-out/replay path.
	broker := gateway.NewBroker(gateway.BrokerConfig{})
	// Tagging + dependency orchestration share one board publisher so desktop
	// subscribers observe tag/dependency/review deltas from every surface.
	var boardPublisher taskboard.BoardEventPublisher = gateway.NewBoardEventPublisher(broker)
	var tagEnqueue func(ctx context.Context, taskID uuid.UUID, trigger string)
	taskGraphSvc, err := taskboard.NewTaskGraphService(
		pool,
		taskboard.WithTaskGraphEventPublisher(boardPublisher),
		taskboard.WithTaskGraphQueueObserver(func(ctx context.Context, queue, state string, size int64) {
			instruments.RecordQueueBacklog(ctx, queue, state, size)
		}),
	)
	if err != nil {
		return fmt.Errorf("init deps service: %w", err)
	}
	// Offline queued sessions are claimed by a background dispatcher once
	// their target device is online. A zero interval disables it entirely.
	var queueDispatcher *taskboard.QueueDispatcher
	if cfg.QueueDispatchInterval > 0 {
		queueDispatcher, err = taskboard.NewQueueDispatcher(taskGraphSvc, taskboard.QueueDispatcherConfig{
			Interval: cfg.QueueDispatchInterval,
			Logger:   logger,
		})
		if err != nil {
			return fmt.Errorf("init queue dispatcher: %w", err)
		}
	}
	boardSvc, err := taskboard.NewBoardService(
		pool,
		taskboard.WithBoardEventPublisher(boardPublisher),
		taskboard.WithBoardDependencyService(taskGraphSvc),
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
		taskboard.WithBoardTaskChangeHook(func(ctx context.Context, taskID uuid.UUID, trigger string) {
			if tagEnqueue != nil {
				tagEnqueue(ctx, taskID, trigger)
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("init board service: %w", err)
	}
	builtinExec, err := builtin.NewExecutor(pool, boardSvc,
		// Agent-created/updated tasks call the board Tx path directly, which
		// bypasses the RPC task-change hook. Adapt the same post-commit enqueue
		// so builtin task_create/task_update feed classification too.
		builtin.WithTaskChangeHook(builtin.TaskChangeHookFunc(func(ctx context.Context, _ uuid.UUID, taskID uuid.UUID, trigger string) {
			if tagEnqueue != nil {
				tagEnqueue(ctx, taskID, trigger)
			}
		})),
	)
	if err != nil {
		return fmt.Errorf("init builtin tool executor: %w", err)
	}

	// 5a. Wire tag auto-classification: durable worker + review RPC API.
	// The worker is fail-open and drains tag_classification_runs in the
	// background; create/update hooks enqueue runs after commit.
	tagStore := tagging.NewStore(pool)
	tagPolicyCache := tagging.NewPolicyCache(tagging.PolicyCacheConfig{})
	tagSvc, err := tagging.NewService(tagging.ServiceConfig{
		Store:     tagStore,
		Secrets:   vaultSvc,
		Publisher: boardPublisher,
		Logger:    logger,
		Metrics:   obsTaggingMetrics{instruments: instruments},
		Tracer:    tracer,
		Policies:  tagPolicyCache,
	})
	if err != nil {
		return fmt.Errorf("init tagging service: %w", err)
	}
	tagWorker, err := tagging.NewWorker(tagging.WorkerConfig{
		Service: tagSvc,
		Logger:  logger,
		Metrics: obsTaggingMetrics{instruments: instruments},
	})
	if err != nil {
		return fmt.Errorf("init tagging worker: %w", err)
	}
	tagAPI, err := tagging.NewAPI(tagging.APIConfig{
		Pool:           pool,
		Publisher:      boardPublisher,
		ScopeExtractor: auth.ScopeFromContext,
		Policies:       tagPolicyCache,
	})
	if err != nil {
		return fmt.Errorf("init tagging api: %w", err)
	}
	tagEnqueue = newTaggingEnqueueHook(tagWorker, logger)

	// 5b. Wire long-term memory (): memory_search/memory_write builtins plus
	// the durable extraction worker. DeterministicExtractor is the safe,
	// no-network default; AGENT_MESH_MEMORY_EXTRACTOR=llm opts into the catalog +
	// Vault backed path with a fail-open deterministic fallback.
	memory.RegisterWithConfig(builtinExec, memory.ServiceConfig{Embedder: memoryEmbedder})
	memoryWorker, err := memory.NewWorker(memory.WorkerConfig{
		Pool:      pool,
		Extractor: buildMemoryExtractor(ctx, cfg, catalogSvc, vaultSvc, logger),
		Embedder:  memoryEmbedder,
		Logger:    logger,
	})
	if err != nil {
		return fmt.Errorf("init memory worker: %w", err)
	}
	memoryEnqueue := newMemoryEnqueueHook(memoryWorker, logger)

	// 5c. Wire A2A delegation. Tickets are signed with dedicated A2A
	// signing material (Ed25519 preferred, legacy HS256 fallback) shared only
	// with worker nodes, never the Hub's user-JWT signing key. When neither key
	// is present, ticket issuance is disabled (fail closed) instead of silently
	// deriving from the JWT key.
	ticketIssuer, err := newA2ATicketIssuer(cfg, logger)
	if err != nil {
		return err
	}
	delegationSvc, err := delegation.NewDelegationService(
		pool,
		ticketIssuer,
		delegation.WithDelegationScopeExtractor(auth.ScopeFromContext),
	)
	if err != nil {
		return fmt.Errorf("init delegation service: %w", err)
	}

	// 6. Initialize WireGuard relay & enrollment controller (wired with jwtMgr as DeviceTokenIssuer).
	wgController := wgrelay.NewController(
		pool,
		nil,
		nil,
		nil,
		jwtMgr,
		wgrelay.Config{
			HubPublicKey:      cfg.HubWGPublicKey,
			HubEndpoint:       cfg.HubWGEndpoint,
			HubJoinURL:        cfg.HubJoinURL,
			InterfaceName:     cfg.WGInterfaceName,
			UAPISocketDir:     cfg.WGUAPISocketDir,
			DisableKernelSync: !cfg.WGEnabled,
			ActorExtractor: func(ctx context.Context) (*uuid.UUID, *uuid.UUID) {
				p, ok := auth.PrincipalFromContext(ctx)
				if !ok {
					return nil, nil
				}
				return p.UserID, p.DeviceID
			},
		},
	)

	// 7. Initialize the Gateway Flusher, approval/notification services, Server, and Dual-Plane Listener.
	// The broker was created in step 5 so orchestrator board deltas share it.
	flusher, err := gateway.NewFlusher(gateway.FlusherConfig{
		Pool:          pool,
		FlushInterval: cfg.BlockFlushInterval,
		Logger:        logger,
	})
	if err != nil {
		return fmt.Errorf("init flusher: %w", err)
	}

	// Approval notifier dispatches redacted summaries asynchronously; Wait drains in-flight sends on shutdown.
	notifier := notification.NewNotifier(notification.NotifierConfig{
		Pool:         pool,
		Vault:        vaultSvc,
		WebPushVAPID: webPushVAPID,
		OnError: func(channelID uuid.UUID, channelType authv1.NotificationChannelType, err error) {
			// Never log upstream response bodies or secrets: redact before logging.
			redacted, _ := protocol.DefaultRedactor.RedactText(err.Error())
			logger.Warn("notification channel dispatch failed",
				slog.String("channel_id", channelID.String()),
				slog.String("channel_type", channelType.String()),
				slog.String("error", redacted),
			)
		},
	})
	defer notifier.Wait()

	approvalSvc, err := approval.NewService(approval.ServiceConfig{
		Pool:            pool,
		Notifier:        notifier,
		ScopeExtractor:  auth.ScopeFromContext,
		WakeupPublisher: &sessionWakeupPublisher{broker: broker},
		Lifecycle:       &approvalLifecyclePublisher{broker: broker},
		Metrics:         obsApprovalMetrics{instruments: instruments},
	})
	if err != nil {
		return fmt.Errorf("init approval service: %w", err)
	}
	notificationSvc, err := notification.NewService(notification.ServiceConfig{
		Pool:           pool,
		Vault:          vaultSvc,
		Notifier:       notifier,
		ScopeExtractor: auth.ScopeFromContext,
	})
	if err != nil {
		return fmt.Errorf("init notification service: %w", err)
	}

	// Reaper convergence is applied after the SQL pass: sessions it transitioned
	// still need board auto-transition/retry and child-budget release, and
	// sessions stranded in waiting_approval by an expired approval must resume.
	postReconcile = func(ctx context.Context) {
		if n, err := boardSvc.ConvergeTerminalSessions(ctx, cfg.ReaperLimit); err != nil {
			logger.Warn("board terminal convergence failed", slog.Any("error", err))
		} else if n > 0 {
			logger.Info("board terminal convergence applied", slog.Int("sessions", n))
		}
		if n, err := approvalSvc.ReconcileExpiredApprovals(ctx, cfg.ReaperLimit); err != nil {
			logger.Warn("approval expiration convergence failed", slog.Any("error", err))
		} else if n > 0 {
			logger.Info("approval expiration convergence applied", slog.Int("sessions", n))
		}
	}

	gwServer, err := gateway.NewServer(gateway.ServerConfig{
		Pool:         pool,
		Broker:       broker,
		Flusher:      flusher,
		ChatStreamer: llmGw,
		Board:        boardSvc,
		Logger:       logger,
		Tracer:       tracer,
		HTTPAuthenticator: func(r *http.Request) (db.Scope, error) {
			return authenticateHTTPViaJWT(r, jwtMgr, pool, httpDeviceAuthConfig{
				AllowLoopbackDeviceAuth: cfg.AllowLoopbackDeviceAuth,
				TrustedProxyHeaders:     cfg.TrustedProxyHeaders,
			})
		},
		OnSessionCompleted: memoryEnqueue,
	})
	if err != nil {
		return fmt.Errorf("init gateway server: %w", err)
	}

	// 7b. Authenticator for the 443/TCP WSS fallback tunnel. When set, the
	// dual-plane server mounts /v1/node/tunnel on the public plane and proxies
	// authenticated node RPCs into the internal WireGuard-plane mux.
	deviceAuthenticator, err := wss.NewDBDeviceAuthenticator(pool, jwtMgr)
	if err != nil {
		return fmt.Errorf("init wss tunnel authenticator: %w", err)
	}

	dualPlane, err := gateway.NewDualPlaneServer(
		gateway.DualPlaneConfig{
			InternalAddr:            cfg.InternalAddr,
			PublicAddr:              cfg.PublicAddr,
			PublicTLSCertFile:       cfg.PublicTLSCertFile,
			PublicTLSKeyFile:        cfg.PublicTLSKeyFile,
			ACMEDomains:             cfg.ACMEDomains,
			ACMECacheDir:            cfg.ACMECacheDir,
			ACMEEmail:               cfg.ACMEEmail,
			AllowInsecurePublicHTTP: cfg.AllowInsecurePublicHTTP,
			RateLimitRPS:            cfg.RateLimitRPS,
			RateLimitBurst:          cfg.RateLimitBurst,
			MaxBodyBytes:            cfg.MaxBodyBytes,
			TrustedProxyHeaders:     cfg.TrustedProxyHeaders,
		},
		gateway.ServerDeps{
			AuthService:            authSvc,
			AdminService:           adminSvc,
			EnrollmentService:      wgController,
			VaultService:           vaultHandler,
			StorageService:         storageSvc,
			HubControlService:      gwServer,
			CheckpointService:      gwServer,
			ApprovalService:        approvalSvc,
			NotificationService:    notificationSvc,
			TaskBoardService:       boardSvc,
			TaggingService:         tagAPI,
			TaskGraphService:       taskboard.NewTaskGraphHandler(taskGraphSvc),
			BuiltinToolService:     builtinExec,
			DelegationService:      delegationSvc,
			LocalStorageHandler:    localHandler,
			GatewayServer:          gwServer,
			WebFS:                  web.WithVAPIDPublicKey(web.Assets, webPushVAPID.PublicKey()),
			WSSTunnelAuthenticator: deviceAuthenticator,
			Interceptors:           []connect.Interceptor{gateway.NewTracingInterceptor(tracer), authInterceptor},
			Readiness:              dbReadinessChecker{pool: pool},
		},
	)
	if err != nil {
		return fmt.Errorf("init dual-plane gateway: %w", err)
	}

	// 8. Run background loops (Flusher, Reaper, optional WG controller) + DualPlaneServer.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	var bgWG sync.WaitGroup

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		flusher.Start(runCtx)
	}()

	// Queue-depth gauges refresh in the background; a failed scrape only logs.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := queueMetrics.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("queue metrics collector exited unexpectedly", slog.Any("error", err))
		}
	}()

	if storageGC != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := storageGC.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("storage GC exited unexpectedly", slog.Any("error", err))
			}
		}()
	}

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := reap.Start(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("reaper exited unexpectedly", slog.Any("error", err))
			runCancel()
		}
	}()

	// Memory extraction is fail-open: an unexpected exit is logged but never
	// takes the Hub down; runCtx cancellation stops it gracefully.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := memoryWorker.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("memory extraction worker exited unexpectedly", slog.Any("error", err))
		}
	}()

	// Tag classification is fail-open: an unexpected exit is logged but never
	// takes the Hub down; runCtx cancellation stops it gracefully.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := tagWorker.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("tagging worker exited unexpectedly", slog.Any("error", err))
		}
	}()

	// Queue dispatch is fail-open too: claim failures are logged per session and
	// the loop keeps running; runCtx cancellation is a graceful stop.
	if queueDispatcher != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := queueDispatcher.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("queue dispatcher exited unexpectedly", slog.Any("error", err))
			}
		}()
	}

	// Usage snapshot sweep is fail-open: a capture failure is logged per
	// workspace and the loop keeps running.
	if usageSnapshotSweeper != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := usageSnapshotSweeper.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("usage snapshot sweeper exited unexpectedly", slog.Any("error", err))
			}
		}()
	}

	if cfg.WGEnabled {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := wgController.Start(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("wgrelay controller exited unexpectedly", slog.Any("error", err))
				runCancel()
			}
		}()
	}

	srvErrCh := make(chan error, 1)
	go func() {
		logger.Info("starting agent-hub dual-plane gateway",
			slog.String("internal_addr", cfg.InternalAddr),
			slog.String("public_addr", cfg.PublicAddr),
		)
		srvErrCh <- dualPlane.Start(runCtx)
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining gateway")
	case err := <-srvErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			serveErr = err
			logger.Error("dual-plane server exited with error", slog.Any("error", err))
		}
	}

	runCancel()
	shutdownErr := gateway.GracefulShutdown(context.Background(), gateway.ShutdownConfig{
		DualPlane: dualPlane,
		Broker:    broker,
		Flusher:   flusher,
		Timeout:   cfg.ShutdownTimeout,
		Logger:    logger,
	})
	bgWG.Wait()

	return errors.Join(serveErr, shutdownErr)
}

// memoryEnqueueConcurrency bounds in-flight post-session memory enqueues so a
// burst of finished sessions cannot spawn unbounded goroutines or DB work.
const memoryEnqueueConcurrency = 4

// memoryEnqueueTimeout caps a single enqueue's DB work. Enqueue runs detached
// from the RPC context (which is canceled once the response is written).
const memoryEnqueueTimeout = 30 * time.Second

// memoryEnqueueHook adapts a memory.Worker into gateway's non-blocking
// OnSessionCompleted hook. It is fail-open: a saturated or failing enqueue only
// logs; it never propagates back into SessionFinish.
type memoryEnqueueHook func(ctx context.Context, sessionID uuid.UUID)

func newMemoryEnqueueHook(worker *memory.Worker, logger *slog.Logger) memoryEnqueueHook {
	sem := make(chan struct{}, memoryEnqueueConcurrency)
	return func(ctx context.Context, sessionID uuid.UUID) {
		if worker == nil || sessionID == uuid.Nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			logger.Warn("memory enqueue saturated; dropping session",
				slog.String("session_id", sessionID.String()))
			return
		}
		enqueueCtx := context.WithoutCancel(ctx)
		go func() {
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("memory enqueue panicked",
						slog.String("session_id", sessionID.String()), slog.Any("panic", r))
				}
			}()
			ctx, cancel := context.WithTimeout(enqueueCtx, memoryEnqueueTimeout)
			defer cancel()
			if _, _, err := worker.Enqueue(ctx, sessionID); err != nil {
				if errors.Is(err, memory.ErrNoSessionMessages) || errors.Is(err, memory.ErrSessionNotFound) {
					logger.Debug("memory enqueue skipped",
						slog.String("session_id", sessionID.String()), slog.Any("error", err))
					return
				}
				logger.Warn("memory enqueue failed",
					slog.String("session_id", sessionID.String()), slog.Any("error", err))
			}
		}()
	}
}

// taggingEnqueueConcurrency bounds detached classification enqueues so a burst
// of task mutations cannot spawn unbounded DB work.
const taggingEnqueueConcurrency = 4

// taggingEnqueueTimeout caps one enqueue's DB work.
const taggingEnqueueTimeout = 15 * time.Second

// newTaggingEnqueueHook adapts the tagging worker into BoardService's
// post-commit task-change callback. It is fail-open and never blocks the RPC.
func newTaggingEnqueueHook(worker *tagging.Worker, logger *slog.Logger) func(ctx context.Context, taskID uuid.UUID, trigger string) {
	sem := make(chan struct{}, taggingEnqueueConcurrency)
	return func(ctx context.Context, taskID uuid.UUID, trigger string) {
		if worker == nil || taskID == uuid.Nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			logger.Warn("tagging enqueue saturated; dropping trigger",
				slog.String("task_id", taskID.String()), slog.String("trigger", trigger))
			return
		}
		enqueueCtx := context.WithoutCancel(ctx)
		go func() {
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("tagging enqueue panicked",
						slog.String("task_id", taskID.String()), slog.Any("panic", r))
				}
			}()
			ctx, cancel := context.WithTimeout(enqueueCtx, taggingEnqueueTimeout)
			defer cancel()
			if _, err := worker.Enqueue(ctx, taskID, tagging.Trigger(trigger)); err != nil {
				logger.Warn("tagging enqueue failed",
					slog.String("task_id", taskID.String()),
					slog.String("trigger", trigger), slog.Any("error", err))
			}
		}()
	}
}

func validatePublicListenerConfig(cfg Config) error {
	if (cfg.PublicTLSCertFile != "") != (cfg.PublicTLSKeyFile != "") {
		return errors.New("AGENT_MESH_TLS_CERT and AGENT_MESH_TLS_KEY must both be set")
	}
	if cfg.PublicTLSCertFile == "" && len(cfg.ACMEDomains) == 0 && !cfg.AllowInsecurePublicHTTP {
		return errors.New("public plane requires AGENT_MESH_TLS_CERT/KEY, AGENT_MESH_ACME_DOMAINS, or --allow-insecure-http")
	}
	return nil
}

func resolveLocalStorageBaseURL(cfg Config) (string, error) {
	if baseURL := strings.TrimRight(strings.TrimSpace(cfg.StorageLocalBaseURL), "/"); baseURL != "" {
		return baseURL, nil
	}
	if joinURL := strings.TrimRight(strings.TrimSpace(cfg.HubJoinURL), "/"); joinURL != "" {
		return joinURL, nil
	}
	scheme := "https"
	if cfg.AllowInsecurePublicHTTP && cfg.PublicTLSCertFile == "" && len(cfg.ACMEDomains) == 0 {
		scheme = "http"
	}
	host, port, err := net.SplitHostPort(cfg.PublicAddr)
	if err == nil {
		if (host == "" || host == "0.0.0.0" || host == "::") && len(cfg.ACMEDomains) > 0 {
			if domain := strings.TrimSpace(cfg.ACMEDomains[0]); domain != "" {
				if port == "" || (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
					return fmt.Sprintf("%s://%s", scheme, domain), nil
				}
				return fmt.Sprintf("%s://%s:%s", scheme, domain, port), nil
			}
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			return "", fmt.Errorf("AGENT_MESH_STORAGE_LOCAL_BASE_URL or AGENT_MESH_HUB_JOIN_URL is required when AGENT_MESH_STORAGE_BACKEND=local and --public-addr (%q) uses an empty/wildcard host", cfg.PublicAddr)
		}
	}
	return fmt.Sprintf("%s://%s", scheme, cfg.PublicAddr), nil
}

// localStorageSigningSecret returns the HMAC key used to sign local object
// storage URLs. When AGENT_MESH_STORAGE_SIGNING_SECRET is not configured, a
// dedicated key is derived from the JWT signing key with a domain-separation
// label instead of reusing the JWT key directly, so the two purposes never
// share raw key material.
func localStorageSigningSecret(cfg Config) []byte {
	if cfg.StorageSigningSecret != "" {
		return []byte(cfg.StorageSigningSecret)
	}
	mac := hmac.New(sha256.New, []byte(cfg.JWTSigningKey))
	mac.Write([]byte("agent-mesh/storage/local-url-signing/v1"))
	return mac.Sum(nil)
}

func buildStorageBackend(cfg Config) (storage.Backend, http.Handler, error) {
	switch cfg.StorageBackend {
	case "local":
		baseURL, err := resolveLocalStorageBaseURL(cfg)
		if err != nil {
			return nil, nil, err
		}
		lb, err := storage.NewLocalBackend(storage.LocalConfig{
			RootDir:       cfg.StorageLocalDir,
			BaseURL:       baseURL,
			SigningSecret: localStorageSigningSecret(cfg),
		})
		if err != nil {
			return nil, nil, err
		}
		return lb, lb, nil
	default:
		sb, err := storage.NewS3Backend(storage.S3Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKeyID,
			SecretAccessKey: cfg.S3SecretAccessKey,
			SessionToken:    cfg.S3SessionToken,
			ForcePathStyle:  cfg.S3ForcePathStyle,
			BackendType:     cfg.StorageBackend,
		})
		if err != nil {
			return nil, nil, err
		}
		return sb, nil, nil
	}
}

func authenticateHTTPViaJWT(r *http.Request, jwtMgr *auth.JWTManager, pool *pgxpool.Pool, authCfg httpDeviceAuthConfig) (db.Scope, error) {
	var wsID *uuid.UUID
	if rawWS := strings.TrimSpace(r.Header.Get(auth.HeaderWorkspaceID)); rawWS != "" {
		parsed, err := uuid.Parse(rawWS)
		if err != nil || parsed == uuid.Nil {
			return db.Scope{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid X-Workspace-Id header"))
		}
		wsID = &parsed
	}

	// Device JWTs are valid on the HTTP SSE plane too. The explicit
	// X-Device-Token header is checked before Authorization so a device client
	// does not need to fabricate a bearer token.
	if devTok := strings.TrimSpace(r.Header.Get(auth.HeaderDeviceToken)); devTok != "" {
		remoteIP, remoteOK := extractHTTPDeviceClientIP(r, authCfg.TrustedProxyHeaders)
		return authenticateHTTPDeviceToken(r.Context(), pool, jwtMgr, devTok, wsID, remoteIP, remoteOK, authCfg.AllowLoopbackDeviceAuth)
	}

	hdr := strings.TrimSpace(r.Header.Get(auth.HeaderAuthorization))
	if len(hdr) <= 7 || !strings.EqualFold(hdr[:7], "Bearer ") {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
	}
	tok := strings.TrimSpace(hdr[7:])
	if tok == "" {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("empty bearer token"))
	}

	claims, err := jwtMgr.VerifyAccessToken(tok)
	if err != nil {
		if errors.Is(err, auth.ErrWrongTokenType) {
			remoteIP, remoteOK := extractHTTPDeviceClientIP(r, authCfg.TrustedProxyHeaders)
			return authenticateHTTPDeviceToken(r.Context(), pool, jwtMgr, tok, wsID, remoteIP, remoteOK, authCfg.AllowLoopbackDeviceAuth)
		}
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

// approvalLifecyclePublisher fans approval lifecycle changes onto session SSE
// topics. It is fail-open: notifying subscribers must never fail a committed
// approval mutation.
type approvalLifecyclePublisher struct {
	broker *gateway.Broker
}

var _ approval.LifecyclePublisher = (*approvalLifecyclePublisher)(nil)

// PublishApprovalBatch pushes ApprovalRequired plus a WAITING_APPROVAL status
// transition. Each ToolApproval carries the checkpoint, expected tree SHA and
// fencing token frozen for the batch.
func (p *approvalLifecyclePublisher) PublishApprovalBatch(_ context.Context, ev approval.ApprovalBatchEvent) error {
	sessionID := ev.SessionID.String()
	_, _ = p.broker.PublishApprovalRequired(sessionID, &hubv1.ApprovalRequiredEvent{
		ApprovalBatchId: ev.ApprovalBatchID.String(),
		Approvals:       ev.Approvals,
	})
	_, _ = p.broker.PublishSessionStatus(sessionID, &hubv1.SessionStatusEvent{
		PreviousStatus: hubv1.SessionStatus_SESSION_STATUS_ACTIVE,
		NewStatus:      hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL,
		Reason:         "approval_required",
	})
	return nil
}

// PublishSessionStatus forwards a lifecycle transition (e.g. expired approval
// returning a session to active).
func (p *approvalLifecyclePublisher) PublishSessionStatus(_ context.Context, _ uuid.UUID, sessionID uuid.UUID, previousStatus, status, reason string) error {
	_, _ = p.broker.PublishSessionStatus(sessionID.String(), &hubv1.SessionStatusEvent{
		PreviousStatus: dbSessionStatusToProtoMain(previousStatus),
		NewStatus:      dbSessionStatusToProtoMain(status),
		Reason:         reason,
	})
	return nil
}

func dbSessionStatusToProtoMain(status string) hubv1.SessionStatus {
	switch status {
	case "queued":
		return hubv1.SessionStatus_SESSION_STATUS_QUEUED
	case "active":
		return hubv1.SessionStatus_SESSION_STATUS_ACTIVE
	case "waiting_approval":
		return hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL
	case "waiting_input":
		return hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT
	case "paused":
		return hubv1.SessionStatus_SESSION_STATUS_PAUSED
	case "completed":
		return hubv1.SessionStatus_SESSION_STATUS_COMPLETED
	case "failed":
		return hubv1.SessionStatus_SESSION_STATUS_FAILED
	case "aborted":
		return hubv1.SessionStatus_SESSION_STATUS_ABORTED
	case "archived":
		return hubv1.SessionStatus_SESSION_STATUS_ARCHIVED
	default:
		return hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED
	}
}
