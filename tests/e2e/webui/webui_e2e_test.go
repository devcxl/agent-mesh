package webui

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/devcxl/agent-mesh/internal/testhub"
)

const (
	optInEnv        = "AGENT_MESH_WEB_UI_E2E"
	artifactsEnv    = "AGENT_MESH_WEB_UI_E2E_ARTIFACTS"
	keepDBEnv       = "AGENT_MESH_WEB_UI_E2E_KEEP_DB"
	playwrightDir   = "web/e2e-real"
	approvalTool    = "bash"
	tagName         = "e2e-ui-tag"
	tagColor        = "#3b82f6"
	dbCreateTimeout = 60 * time.Second
)

// TestWebUIRealHub provisions a disposable database, starts the real in-process
// Hub with the embedded web assets, seeds one tag and one pending approval, and
// hands the Hub's public URL to the Playwright suite in web/e2e-real.
//
// Everything the browser touches is real: static assets from web.Assets, the
// ConnectRPC auth/task/approval services, PostgreSQL RLS, and the SSE streams.
// Only session execution is excluded because it would require a running Node.
func TestWebUIRealHub(t *testing.T) {
	if strings.TrimSpace(os.Getenv(optInEnv)) != "1" {
		t.Skipf("%s=1 is required to run the real-Hub Web UI E2E suite", optInEnv)
	}
	adminDSN := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if adminDSN == "" {
		t.Skip("DATABASE_URL is required; point it at a disposable PostgreSQL server with pgvector")
	}

	root := repoRoot(t)
	dbName, dbDSN := createDisposableDatabase(t, adminDSN)
	registerDropDatabase(t, adminDSN, dbName)
	migrate(t, dbDSN, filepath.Join(root, "sql", "migrations"))

	// testhub.New -> db.OpenTestPools reads DATABASE_URL from the process
	// environment, so point it at the freshly migrated disposable database for
	// the remainder of this test. t.Setenv restores the old value in cleanup.
	t.Setenv("DATABASE_URL", dbDSN)

	hub := testhub.New(t, testhub.Options{
		OwnerEmail:    "webui-e2e-" + uuid.NewString() + "@example.invalid",
		OwnerPassword: "webui-e2e-password-" + uuid.NewString(),
		OwnerName:     "Web UI E2E Owner",
	})

	workspaceID := hub.Bootstrap.WorkspaceID
	tagID := seedTag(t, hub.SysPool, workspaceID)
	seedPendingApproval(t, hub.SysPool, workspaceID, hub.AgentID)

	runPlaywright(t, root, hub, tagID)
}

// repoRoot walks up from this file until it finds go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test file path")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", file)
		}
		dir = parent
	}
}

// createDisposableDatabase creates a uniquely named database on the server in
// adminDSN and returns its admin DSN. DATABASE_URL is only used to issue
// CREATE DATABASE/DROP, never as the Hub's data source.
func createDisposableDatabase(t *testing.T, adminDSN string) (name, dsn string) {
	t.Helper()

	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("generate database suffix: %v", err)
	}
	name = "agent_mesh_webui_e2e_" + hex.EncodeToString(suffix)

	ctx, cancel := context.WithTimeout(context.Background(), dbCreateTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect to DATABASE_URL: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create disposable database %s: %v", name, err)
	}

	return name, dsnWithDatabase(t, adminDSN, name)
}

// registerDropDatabase drops the disposable database after every pool opened by
// testhub has been closed (t.Cleanup runs last-in-first-out).
func registerDropDatabase(t *testing.T, adminDSN, name string) {
	t.Helper()

	if strings.TrimSpace(os.Getenv(keepDBEnv)) == "1" {
		t.Logf("%s=1 set; keeping disposable database %s", keepDBEnv, name)
		return
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		conn, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Logf("drop database %s: connect: %v", name, err)
			return
		}
		defer func() { _ = conn.Close(ctx) }()

		stmt := "DROP DATABASE IF EXISTS " + pgx.Identifier{name}.Sanitize() + " WITH (FORCE)"
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
	})
}

func dsnWithDatabase(t *testing.T, dsn, database string) string {
	t.Helper()

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	parsed.Path = "/" + database
	return parsed.String()
}

// migrate applies the repository's goose migrations as a library so the opt-in
// suite never shells out to the goose binary.
func migrate(t *testing.T, dsn, dir string) {
	t.Helper()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open migration database: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("set goose dialect: %v", err)
	}
	goose.SetLogger(goose.NopLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := goose.UpContext(ctx, db, dir); err != nil {
		t.Fatalf("run goose migrations from %s: %v", dir, err)
	}
}

// seedTag inserts a real workspace tag so the browser can prove tag data is
// read from PostgreSQL rather than mocked.
func seedTag(t *testing.T, pool *pgxpool.Pool, workspaceID uuid.UUID) uuid.UUID {
	t.Helper()

	id := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_tags (id, workspace_id, name, description, color)
		VALUES ($1, $2, $3, 'seeded by tests/e2e/webui', $4)`,
		id, workspaceID, tagName, tagColor,
	); err != nil {
		t.Fatalf("seed tag: %v", err)
	}
	return id
}

// seedPendingApproval inserts the minimal real rows behind one pending tool
// approval (session -> message -> block -> approval) so the browser can render
// and resolve it through the real ApprovalService.
func seedPendingApproval(t *testing.T, pool *pgxpool.Pool, workspaceID, agentID uuid.UUID) uuid.UUID {
	t.Helper()

	sessionID := uuid.New()
	messageID := uuid.New()
	blockID := uuid.New()
	approvalID := uuid.New()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin approval seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, max_budget_usd, status, execution_fencing_token)
		VALUES ($1, $2, $3, 'Web UI E2E session', 5.000000, 'active', 1)`,
		sessionID, workspaceID, agentID,
	); err != nil {
		t.Fatalf("seed approval session: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, role, status) VALUES ($1, $2, 'assistant', 'completed')`,
		messageID, sessionID,
	); err != nil {
		t.Fatalf("seed approval message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'tool_use', 'bash')`,
		blockID, messageID,
	); err != nil {
		t.Fatalf("seed approval message block: %v", err)
	}
	// Point the session head at the message so ListMessages and the SSE
	// snapshot return the branch the browser renders.
	if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
		sessionID, messageID,
	); err != nil {
		t.Fatalf("seed approval session head: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tool_approvals (
			id, workspace_id, session_id, message_block_id, tool_name,
			arguments_snapshot, risk_reason, expires_at
		) VALUES ($1, $2, $3, $4, $5, '{"command":"echo web-ui-e2e"}', 'seeded approval', now() + interval '30 minutes')`,
		approvalID, workspaceID, sessionID, blockID, approvalTool,
	); err != nil {
		t.Fatalf("seed pending approval: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit approval seed: %v", err)
	}
	return approvalID
}

// runPlaywright invokes the isolated Playwright project against hub.PublicURL.
// The project has its own package.json and never touches the docs npm tree.
func runPlaywright(t *testing.T, root string, hub *testhub.Hub, tagID uuid.UUID) {
	t.Helper()

	dir := filepath.Join(root, playwrightDir)
	binary := filepath.Join(dir, "node_modules", ".bin", "playwright")
	if _, err := os.Stat(binary); err != nil {
		t.Fatalf("Playwright is not installed in %s; run `npm ci` there first: %v", dir, err)
	}

	cmd := exec.Command(binary, "test")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"HUB_URL="+hub.PublicURL,
		"OWNER_EMAIL="+hub.OwnerEmail,
		"OWNER_PASSWORD="+hub.OwnerPassword,
		"WORKSPACE_ID="+hub.Bootstrap.WorkspaceID.String(),
		"WORKSPACE_NAME="+hub.Bootstrap.WorkspaceName,
		"TAG_ID="+tagID.String(),
		"TAG_NAME="+tagName,
		"APPROVAL_TOOL_NAME="+approvalTool,
	)
	if artifacts := strings.TrimSpace(os.Getenv(artifactsEnv)); artifacts != "" {
		cmd.Env = append(cmd.Env, "WEB_UI_E2E_ARTIFACTS="+artifacts)
	}

	output, err := cmd.CombinedOutput()
	if len(output) > 0 {
		t.Logf("playwright output:\n%s", output)
	}
	if err != nil {
		t.Fatalf("real-Hub Web UI E2E failed: %v", err)
	}
}
