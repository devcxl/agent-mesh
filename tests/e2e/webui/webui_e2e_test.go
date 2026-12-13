package webui

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"golang.org/x/crypto/bcrypt"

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
		OwnerEmail:         "webui-e2e-" + uuid.NewString() + "@example.invalid",
		OwnerPassword:      "webui-e2e-password-" + uuid.NewString(),
		OwnerName:          "Web UI E2E Owner",
		EnableTaskDispatch: true,
		EnablePasskey:      true,
	})

	workspaceID := hub.Bootstrap.WorkspaceID
	// testhub's admin-console fixture grants an online worker. The run-action
	// test below asserts the queued path when no worker is online, so keep the
	// granted device for roster/device coverage but mark it offline here.
	markSeedDeviceOffline(t, hub.SysPool, hub.DeviceID)
	tagID := seedTag(t, hub.SysPool, workspaceID)
	approval := seedPendingApproval(t, hub.SysPool, workspaceID, hub.AgentID)
	// A real WIP limit on Review lets the browser prove the wip_override_confirmed
	// retry path without changing the canonical five-column board.
	seedWipLimit(t, hub.SysPool, hub.Bootstrap.BoardID, 1)
	// An offline execute worker makes StartTaskSession exercise the real queued
	// dispatch path; no Node runs in this suite, so the session cannot become
	// active and the UI asserts the queued state.
	worktreeID := seedOfflineWorker(t, hub.SysPool, workspaceID, hub.Bootstrap.UserID)
	suggestion := seedTagSuggestion(t, hub.SysPool, workspaceID, hub.Bootstrap.BoardID, tagID, worktreeID)
	checkpoint := seedCheckpointSession(t, hub.SysPool, workspaceID, hub.AgentID)
	// waiting_input is the idle multi-turn state: the composer is enabled and
	// AppendUserMessage/CloseSession act on this session, while the active
	// approval session above proves the busy state is rejected by the Hub.
	multiturn := seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID)
	attachmentSession := seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID)
	closeSession := seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID)
	sseSession := seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID)
	// Transcript recovery fixtures: two idle sessions prove A→B→A keeps each
	// transcript, one idle session proves reconnect recovery, and two chained
	// branches prove peer checkpoint restores and late pages cannot merge the
	// old branch back in.
	recovery := recoveryFixtures{
		SwapA:     seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID),
		SwapB:     seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID),
		Reconnect: seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID),
		Close:     seedMultiturnSession(t, hub.SysPool, workspaceID, hub.AgentID),
		Peer:      seedTranscriptChain(t, hub.SysPool, workspaceID, hub.AgentID, 8, 3, "peer restore"),
		LatePage:  seedTranscriptChain(t, hub.SysPool, workspaceID, hub.AgentID, 60, 5, "late page"),
	}
	// Keep the shared admin usage feed ordered as its fixtures expect: the
	// recovery sessions are older than every other seeded row.
	backdateSessionRows(t, hub.SysPool, recovery.SwapA.SessionID)
	backdateSessionRows(t, hub.SysPool, recovery.SwapB.SessionID)
	backdateSessionRows(t, hub.SysPool, recovery.Reconnect.SessionID)
	backdateSessionRows(t, hub.SysPool, recovery.Close.SessionID)
	// A viewer proves the admin console's read-only RBAC path end to end: the
	// seeded second member is a plain member, and this viewer has a password so
	// Playwright can sign in as a non-admin in a second browser context.
	viewer := seedViewer(t, hub.SysPool, workspaceID)
	// A workspace admin is not a system admin: it may manage workspace secrets
	// and channels but the model catalog stays read-only for it.
	workspaceAdmin := seedWorkspaceAdmin(t, hub.SysPool, workspaceID)
	// Phase B surfaces (issue #123): a real budget makes utilization deterministic
	// and a stored XSS payload proves memory content is rendered as text.
	seedUsageBudget(t, hub.SysPool, workspaceID, "10.000000")
	xssMemoryID := seedXSSMemory(t, hub.SysPool, workspaceID)
	// Phase B3 audit feed (issue #123): real task_events rows plus a decided
	// approval whose arguments and decision note must never reach the browser.
	audit := seedAuditFeed(t, hub.SysPool, workspaceID, hub.Bootstrap.BoardID, hub.Bootstrap.UserID, hub.AgentID, suggestion.TaskID)

	runPlaywright(t, root, hub, tagID, suggestion, checkpoint, viewer, workspaceAdmin, approval, multiturn, attachmentSession, closeSession, sseSession, recovery, xssMemoryID, audit)
}

// recoveryFixtures groups the sessions the transcript recovery specs drive.
type recoveryFixtures struct {
	SwapA     multiturnFixture
	SwapB     multiturnFixture
	Reconnect multiturnFixture
	Close     multiturnFixture
	Peer      transcriptChainFixture
	LatePage  transcriptChainFixture
}

// backdateSessionRows moves a seeded session and its messages before every other
// fixture. The shared admin usage feed sorts by created_at and its assertions
// assume the two-hour-old usage fixtures are the newest sessions.
func backdateSessionRows(t *testing.T, pool *pgxpool.Pool, sessionID uuid.UUID) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		UPDATE sessions
		SET created_at = now() - interval '30 days', updated_at = now() - interval '30 days'
		WHERE id = $1`, sessionID); err != nil {
		t.Fatalf("backdate session %s: %v", sessionID, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE messages SET created_at = now() - interval '30 days' WHERE session_id = $1`,
		sessionID,
	); err != nil {
		t.Fatalf("backdate session %s messages: %v", sessionID, err)
	}
}

// seedUsageBudget sets the seeded workspace budget and pins the current budget
// period to yesterday so the two-hour-old usage fixture is always inside the
// default window, even when the suite runs just after a month boundary.
func seedUsageBudget(t *testing.T, pool *pgxpool.Pool, workspaceID uuid.UUID, budget string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		UPDATE workspaces
		SET monthly_budget_usd = $2, budget_period_start = now() - interval '1 day'
		WHERE id = $1`, workspaceID, budget,
	); err != nil {
		t.Fatalf("seed usage budget: %v", err)
	}
}

// seedXSSMemory stores an active workspace memory whose content is a script and
// an onerror handler. The console must show it verbatim as text and never
// execute it.
func seedXSSMemory(t *testing.T, pool *pgxpool.Pool, workspaceID uuid.UUID) uuid.UUID {
	t.Helper()

	id := uuid.New()
	content := `<script>window.__pwned=1</script><img src=x onerror="window.__pwned=1">Web UI XSS marker`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		INSERT INTO memories (
			id, workspace_id, memory_type, content, importance, confidence, trust_level
		) VALUES ($1, $2, 'fact', $3, 3, 0.500000, 'unverified')`,
		id, workspaceID, content,
	); err != nil {
		t.Fatalf("seed xss memory: %v", err)
	}
	return id
}

// Audit feed fixtures (issue #123, Phase B3). The token/secret/note strings are
// deliberately credential-shaped so the browser suite can prove the redaction
// and projection boundaries: task payloads arrive redacted, and approval
// arguments/decision notes are never part of the response at all.
const (
	auditApprovalSecret = "sk-webuiauditapproval00000000000001"
	auditDecisionNote   = "SECRET_WEBUI_AUDIT_DECISION_NOTE"
	auditPayloadToken   = "ghp_webuiaudittaskpayloadtoken00000001"
	// Assembled from segments so the scanner never sees a literal JWT.
	auditPayloadJWT     = "eyJhbGciOiJIUzI1NiJ9" + "." + "eyJzdWIiOiJ3ZWJ1aS1hdWRpdCJ9" + "." + "c2lnbmF0dXJl"
	auditXSSMarker      = `<img src=x onerror=window.__pwned=1>webui-audit-xss`
	auditPageSize       = 10
	auditPaginationRows = 12
)

// auditFixture is the deterministic slice of the audit feed the browser asserts
// on: one tag_added task event carrying a redaction/XSS payload, one decided
// approval, and a fixed set of older events owned by a dedicated actor so the
// actor filter and pagination are exact.
type auditFixture struct {
	ActorUserID     uuid.UUID
	TaskID          uuid.UUID
	EventID         uuid.UUID
	ApprovalID      uuid.UUID
	SessionID       uuid.UUID
	OldEventID      uuid.UUID
	PaginationTotal int
}

// seedAuditFeed inserts real task_events and a decided tool_approvals row. The
// featured event is created "now" (so date filters include it) and the twelve
// pagination events are old and exclusively owned by a seeded actor, which keeps
// the actor filter total at exactly twelve regardless of other suite activity.
func seedAuditFeed(
	t *testing.T,
	pool *pgxpool.Pool,
	workspaceID, boardID, ownerID, agentID, taskID uuid.UUID,
) auditFixture {
	t.Helper()

	fixture := auditFixture{
		ActorUserID:     uuid.New(),
		TaskID:          taskID,
		EventID:         uuid.New(),
		ApprovalID:      uuid.New(),
		SessionID:       uuid.New(),
		PaginationTotal: auditPaginationRows,
	}
	messageID := uuid.New()
	blockID := uuid.New()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin audit seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status, auth_provider)
		VALUES ($1, $2, 'Web UI E2E Audit Actor', 'member', 'active', 'local')`,
		fixture.ActorUserID, "webui-audit-actor-"+fixture.ActorUserID.String()+"@example.invalid",
	); err != nil {
		t.Fatalf("seed audit actor: %v", err)
	}

	var toColumnID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id FROM task_columns WHERE board_id = $1
		ORDER BY position ASC LIMIT 1`, boardID,
	).Scan(&toColumnID); err != nil {
		t.Fatalf("resolve audit column: %v", err)
	}

	// Featured task event: a tag_added row whose payload carries a redactable
	// token, a JWT, and HTML that must render as text.
	payload := fmt.Sprintf(
		`{"tag":"release","api_key":%q,"authorization":"Bearer %s","note":%q}`,
		auditPayloadToken, auditPayloadJWT, auditXSSMarker,
	)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_events (
			id, workspace_id, task_id, actor_type, actor_user_id, event_type, payload, created_at
		) VALUES ($1, $2, $3, 'user', $4, 'tag_added', $5::jsonb, now())`,
		fixture.EventID, workspaceID, taskID, ownerID, payload,
	); err != nil {
		t.Fatalf("seed audit featured event: %v", err)
	}

	// Twelve older events owned by the dedicated actor: exact actor-filter total
	// and two pages at the 10-row page size.
	for i := 0; i < auditPaginationRows; i += 1 {
		eventID := uuid.New()
		if i == 0 {
			fixture.OldEventID = eventID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_events (
				id, workspace_id, task_id, actor_type, actor_user_id, event_type,
				to_column_id, payload, created_at
			) VALUES ($1, $2, $3, 'user', $4, 'moved', $5, $6::jsonb,
				now() - interval '40 days' + ($7 * interval '1 day'))`,
			eventID, workspaceID, taskID, fixture.ActorUserID, toColumnID,
			fmt.Sprintf(`{"position":"%d"}`, i), i,
		); err != nil {
			t.Fatalf("seed audit paged event %d: %v", i, err)
		}
	}

	// A decided approval with credential-shaped arguments and a decision note.
	// Neither column is part of the audit projection.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, task_id, title, max_budget_usd, status)
		VALUES ($1, $2, $3, $4, 'Web UI E2E audit approval', 5.000000, 'completed')`,
		fixture.SessionID, workspaceID, agentID, taskID,
	); err != nil {
		t.Fatalf("seed audit session: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, role, status)
		VALUES ($1, $2, 'assistant', 'completed')`,
		messageID, fixture.SessionID,
	); err != nil {
		t.Fatalf("seed audit message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'tool_use', 'write_file')`,
		blockID, messageID,
	); err != nil {
		t.Fatalf("seed audit block: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tool_approvals (
			id, workspace_id, session_id, message_block_id, requested_by_user_id,
			tool_name, arguments_snapshot, risk_reason, status, decision_note,
			decided_by_user_id, expires_at, created_at, decided_at
		) VALUES ($1, $2, $3, $4, $5, 'write_file', $6::jsonb,
			'writes a privileged file', 'rejected', $7, $5,
			now() + interval '1 hour', now() - interval '1 minute', now())`,
		fixture.ApprovalID, workspaceID, fixture.SessionID, blockID, ownerID,
		fmt.Sprintf(`{"path":"/etc/shadow","token":%q}`, auditApprovalSecret), auditDecisionNote,
	); err != nil {
		t.Fatalf("seed audit approval: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit audit seed: %v", err)
	}
	return fixture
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
func seedPendingApproval(t *testing.T, pool *pgxpool.Pool, workspaceID, agentID uuid.UUID) approvalFixture {
	t.Helper()

	sessionID := uuid.New()
	messageID := uuid.New()
	blockID := uuid.New()
	approvalID := uuid.New()
	title := "Web UI E2E session"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin approval seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, max_budget_usd, status, execution_fencing_token)
		VALUES ($1, $2, $3, $4, 5.000000, 'active', 1)`,
		sessionID, workspaceID, agentID, title,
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
	return approvalFixture{ApprovalID: approvalID, SessionID: sessionID, Title: title}
}

// seedWipLimit sets a work-in-progress ceiling on one canonical column so the
// board's override confirmation has a real Hub rejection to react to.
func seedWipLimit(t *testing.T, pool *pgxpool.Pool, boardID uuid.UUID, limit int) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		UPDATE task_columns SET wip_limit = $2
		WHERE board_id = $1 AND category = 'review'`, boardID, limit,
	); err != nil {
		t.Fatalf("seed review wip limit: %v", err)
	}
}

// seedOfflineWorker inserts an offline execute device, grants it this workspace,
// and attaches a real worktree. It gives StartTaskSession an eligible target so
// the Hub persists a queued session instead of failing with no_eligible_device.
func seedOfflineWorker(t *testing.T, pool *pgxpool.Pool, workspaceID, ownerID uuid.UUID) uuid.UUID {
	t.Helper()

	deviceID := uuid.New()
	worktreeID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := pool.Exec(ctx, `
		INSERT INTO devices (
			id, device_fingerprint, name, device_type, acl_role, status, owner_user_id
		) VALUES ($1, $2, 'Web UI E2E worker', 'server_node', 'worker_node', 'offline', $3)`,
		deviceID, "webui-e2e-worker-"+deviceID.String(), ownerID,
	); err != nil {
		t.Fatalf("seed worker device: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
		VALUES ($1, $2, 'execute', $3)`,
		deviceID, workspaceID, ownerID,
	); err != nil {
		t.Fatalf("grant worker device: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO worktrees (
			id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha
		) VALUES ($1, $2, $3, 'webui-e2e-worktree', $4, 'e2e/webui', 'main', $5)`,
		worktreeID, workspaceID, deviceID,
		"/tmp/agent-mesh-webui-e2e/"+worktreeID.String(), strings.Repeat("a", 40),
	); err != nil {
		t.Fatalf("seed worker worktree: %v", err)
	}
	return worktreeID
}

// seedTagSuggestion creates one real classifier run whose latest suggestion
// references the seeded vocabulary tag, so the inspector can accept it through
// TaggingService instead of a mocked proposal.
func seedTagSuggestion(
	t *testing.T,
	pool *pgxpool.Pool,
	workspaceID, boardID, tagID, worktreeID uuid.UUID,
) suggestionFixture {
	t.Helper()

	taskID := uuid.New()
	policyID := uuid.New()
	runID := uuid.New()
	title := "Web UI E2E suggestion " + uuid.NewString()[:8]
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var columnID uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT id FROM task_columns WHERE board_id = $1 AND category = 'backlog'
		ORDER BY position ASC LIMIT 1`, boardID,
	).Scan(&columnID); err != nil {
		t.Fatalf("resolve backlog column: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (
			id, board_id, column_id, title, description, priority, position, worktree_id
		) VALUES ($1, $2, $3, $4, 'seeded suggestion target', 'P2', 100, $5)`,
		taskID, boardID, columnID, title, worktreeID,
	); err != nil {
		t.Fatalf("seed suggestion task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tag_classification_policies (
			id, workspace_id, is_enabled, classifier_kind, strategy, auto_apply, allow_new_tag_suggestions
		) VALUES ($1, $2, false, 'typesafe_systemone', 'per_tag_noul', false, false)`,
		policyID, workspaceID,
	); err != nil {
		t.Fatalf("seed classification policy: %v", err)
	}
	suggestions := fmt.Sprintf(
		`[{"tag_id":%q,"tag_name":%q,"confidence":0.930,"reason":"seeded for the Web UI E2E"}]`,
		tagID.String(), tagName,
	)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tag_classification_runs (
			id, policy_id, task_id, status, input_hash, suggestions, finished_at
		) VALUES ($1, $2, $3, 'succeeded', $4, $5::jsonb, now())`,
		runID, policyID, taskID, strings.Repeat("b", 64), suggestions,
	); err != nil {
		t.Fatalf("seed classification run: %v", err)
	}
	return suggestionFixture{TaskID: taskID, Title: title}
}

type suggestionFixture struct {
	TaskID uuid.UUID
	Title  string
}

// runPlaywright invokes the isolated Playwright project against hub.PublicURL.
// The project has its own package.json and never touches the docs npm tree.
func runPlaywright(
	t *testing.T,
	root string,
	hub *testhub.Hub,
	tagID uuid.UUID,
	suggestion suggestionFixture,
	checkpoint checkpointFixture,
	viewer viewerFixture,
	workspaceAdmin viewerFixture,
	approval approvalFixture,
	multiturn multiturnFixture,
	attachmentSession multiturnFixture,
	closeSession multiturnFixture,
	sseSession multiturnFixture,
	recovery recoveryFixtures,
	xssMemoryID uuid.UUID,
	audit auditFixture,
) {
	t.Helper()

	dir := filepath.Join(root, playwrightDir)
	binary := filepath.Join(dir, "node_modules", ".bin", "playwright")
	if _, err := os.Stat(binary); err != nil {
		t.Fatalf("Playwright is not installed in %s; run `npm ci` there first: %v", dir, err)
	}

	args := []string{"test"}
	if grep := strings.TrimSpace(os.Getenv("WEB_UI_E2E_GREP")); grep != "" {
		args = append(args, "-g", grep)
	}
	cmd := exec.Command(binary, args...)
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
		"SUGGESTION_TASK_ID="+suggestion.TaskID.String(),
		"SUGGESTION_TASK_TITLE="+suggestion.Title,
		"CHECKPOINT_SESSION_ID="+checkpoint.SessionID.String(),
		"CHECKPOINT_ID="+checkpoint.CheckpointID.String(),
		"CHECKPOINT_TITLE="+checkpoint.Title,
		"CHECKPOINT_LABEL="+checkpoint.Label,
		"CHECKPOINT_BEFORE_TEXT="+checkpoint.BeforeText,
		"CHECKPOINT_AFTER_TEXT="+checkpoint.AfterText,
		"SECOND_MEMBER_EMAIL="+hub.SecondUserEmail,
		"SECOND_MEMBER_PASSWORD="+hub.SecondUserPassword,
		"VIEWER_EMAIL="+viewer.Email,
		"VIEWER_PASSWORD="+viewer.Password,
		"WORKSPACE_ADMIN_EMAIL="+workspaceAdmin.Email,
		"WORKSPACE_ADMIN_PASSWORD="+workspaceAdmin.Password,
		"ACTIVE_SESSION_ID="+approval.SessionID.String(),
		"ACTIVE_SESSION_TITLE="+approval.Title,
		"MULTITURN_SESSION_ID="+multiturn.SessionID.String(),
		"MULTITURN_SESSION_TITLE="+multiturn.Title,
		"MULTITURN_USER_TEXT="+multiturn.UserText,
		"MULTITURN_ASSISTANT_TEXT="+multiturn.AssistantText,
		"MULTITURN_ATTACH_SESSION_ID="+attachmentSession.SessionID.String(),
		"MULTITURN_ATTACH_SESSION_TITLE="+attachmentSession.Title,
		"MULTITURN_CLOSE_SESSION_ID="+closeSession.SessionID.String(),
		"MULTITURN_CLOSE_SESSION_TITLE="+closeSession.Title,
		"MULTITURN_SSE_SESSION_ID="+sseSession.SessionID.String(),
		"MULTITURN_SSE_SESSION_TITLE="+sseSession.Title,
		"RECOVERY_SWAP_A_ID="+recovery.SwapA.SessionID.String(),
		"RECOVERY_SWAP_A_TITLE="+recovery.SwapA.Title,
		"RECOVERY_SWAP_A_TEXT="+recovery.SwapA.UserText,
		"RECOVERY_SWAP_B_ID="+recovery.SwapB.SessionID.String(),
		"RECOVERY_SWAP_B_TITLE="+recovery.SwapB.Title,
		"RECOVERY_SWAP_B_TEXT="+recovery.SwapB.UserText,
		"RECOVERY_RECONNECT_ID="+recovery.Reconnect.SessionID.String(),
		"RECOVERY_RECONNECT_TITLE="+recovery.Reconnect.Title,
		"RECOVERY_RECONNECT_TEXT="+recovery.Reconnect.UserText,
		"RECOVERY_CLOSE_ID="+recovery.Close.SessionID.String(),
		"RECOVERY_CLOSE_TITLE="+recovery.Close.Title,
		"RECOVERY_CLOSE_TEXT="+recovery.Close.UserText,
		"PEER_RESTORE_SESSION_ID="+recovery.Peer.SessionID.String(),
		"PEER_RESTORE_SESSION_TITLE="+recovery.Peer.Title,
		"PEER_RESTORE_CHECKPOINT_ID="+recovery.Peer.CheckpointID.String(),
		"PEER_RESTORE_CHECKPOINT_LABEL="+recovery.Peer.Label,
		"PEER_RESTORE_KEPT_TEXT="+recovery.Peer.Texts[recovery.Peer.Keep-1],
		"PEER_RESTORE_DROPPED_TEXT="+recovery.Peer.Texts[recovery.Peer.Keep],
		"PEER_RESTORE_KEPT_COUNT="+strconv.Itoa(recovery.Peer.Keep),
		"PEER_RESTORE_TOTAL_COUNT="+strconv.Itoa(len(recovery.Peer.Texts)),
		"LATE_PAGE_SESSION_ID="+recovery.LatePage.SessionID.String(),
		"LATE_PAGE_SESSION_TITLE="+recovery.LatePage.Title,
		"LATE_PAGE_CHECKPOINT_ID="+recovery.LatePage.CheckpointID.String(),
		"LATE_PAGE_KEPT_TEXT="+recovery.LatePage.Texts[recovery.LatePage.Keep-1],
		"LATE_PAGE_DROPPED_TEXT="+recovery.LatePage.Texts[recovery.LatePage.Keep],
		"LATE_PAGE_KEPT_COUNT="+strconv.Itoa(recovery.LatePage.Keep),
		"LATE_PAGE_TOTAL_COUNT="+strconv.Itoa(len(recovery.LatePage.Texts)),
		"AGENT_ID="+hub.AgentID.String(),
		"DEVICE_ID="+hub.DeviceID.String(),
		"USAGE_SESSION_ID="+hub.UsageSessionID.String(),
		"USAGE_MESSAGE_ID="+hub.UsageMessageID.String(),
		"USAGE_DELEGATION_ID="+hub.UsageDelegationID.String(),
		"MEMORY_VERIFIED_ID="+hub.MemoryVerifiedID.String(),
		"MEMORY_UNVERIFIED_ID="+hub.MemoryUnverifiedID.String(),
		"MEMORY_GLOBAL_ID="+hub.MemoryGlobalID.String(),
		"XSS_MEMORY_ID="+xssMemoryID.String(),
		"AUDIT_ACTOR_USER_ID="+audit.ActorUserID.String(),
		"AUDIT_TASK_ID="+audit.TaskID.String(),
		"AUDIT_EVENT_ID="+audit.EventID.String(),
		"AUDIT_APPROVAL_ID="+audit.ApprovalID.String(),
		"AUDIT_SESSION_ID="+audit.SessionID.String(),
		"AUDIT_OLD_EVENT_ID="+audit.OldEventID.String(),
		"AUDIT_PAGINATION_TOTAL="+strconv.Itoa(audit.PaginationTotal),
		"AUDIT_APPROVAL_SECRET="+auditApprovalSecret,
		"AUDIT_DECISION_NOTE="+auditDecisionNote,
		"AUDIT_PAYLOAD_TOKEN="+auditPayloadToken,
		"AUDIT_PAYLOAD_JWT="+auditPayloadJWT,
		"AUDIT_XSS_MARKER="+auditXSSMarker,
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

// checkpointFixture is a real active session with a two-message branch and one
// checkpoint on the earlier message. Restoring through the UI must drop the
// later message from the transcript without deleting it.
type checkpointFixture struct {
	SessionID    uuid.UUID
	CheckpointID uuid.UUID
	Title        string
	Label        string
	BeforeText   string
	AfterText    string
}

func seedCheckpointSession(t *testing.T, pool *pgxpool.Pool, workspaceID, agentID uuid.UUID) checkpointFixture {
	t.Helper()

	suffix := uuid.NewString()[:8]
	fixture := checkpointFixture{
		SessionID:    uuid.New(),
		CheckpointID: uuid.New(),
		Title:        "Web UI E2E checkpoint " + suffix,
		Label:        "before restore " + suffix,
		BeforeText:   "transcript before checkpoint " + suffix,
		AfterText:    "transcript after checkpoint " + suffix,
	}
	firstMessage := uuid.New()
	secondMessage := uuid.New()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin checkpoint seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// A null execution_fencing_token marks a user-only session with no active
	// device epoch, so RestoreCheckpoint does not require a fencing token the
	// web client cannot obtain from the public API.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, max_budget_usd, status)
		VALUES ($1, $2, $3, $4, 5.000000, 'active')`,
		fixture.SessionID, workspaceID, agentID, fixture.Title,
	); err != nil {
		t.Fatalf("seed checkpoint session: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, role, status, created_at)
		VALUES ($1, $2, 'assistant', 'completed', now() - interval '2 minutes')`,
		firstMessage, fixture.SessionID,
	); err != nil {
		t.Fatalf("seed first message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'text', $3)`,
		uuid.New(), firstMessage, fixture.BeforeText,
	); err != nil {
		t.Fatalf("seed first message block: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
		VALUES ($1, $2, $3, 'user', 'completed', now() - interval '1 minute')`,
		secondMessage, fixture.SessionID, firstMessage,
	); err != nil {
		t.Fatalf("seed second message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'text', $3)`,
		uuid.New(), secondMessage, fixture.AfterText,
	); err != nil {
		t.Fatalf("seed second message block: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
		fixture.SessionID, secondMessage,
	); err != nil {
		t.Fatalf("seed checkpoint session head: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO checkpoints (
			id, workspace_id, session_id, message_id, label, git_branch_name, git_head_sha, git_tree_sha
		) VALUES ($1, $2, $3, $4, $5, 'e2e/checkpoint', $6, $7)`,
		fixture.CheckpointID, workspaceID, fixture.SessionID, firstMessage, fixture.Label,
		strings.Repeat("b", 40), strings.Repeat("c", 40),
	); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit checkpoint seed: %v", err)
	}
	return fixture
}

// viewerFixture is a seeded workspace viewer with a local password. The admin
// console must stay hidden for it and the Hub must reject roster reads and
// workspace mutations from this non-admin session.
type viewerFixture struct {
	Email    string
	Password string
}

func seedViewer(t *testing.T, pool *pgxpool.Pool, workspaceID uuid.UUID) viewerFixture {
	t.Helper()

	fixture := viewerFixture{
		Email:    "webui-viewer-" + uuid.NewString() + "@example.invalid",
		Password: "webui-viewer-password-" + uuid.NewString(),
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(fixture.Password), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash viewer password: %v", err)
	}
	userID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin viewer seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
		VALUES ($1, $2, 'Web UI E2E Viewer', 'member', 'active', 'local', $3)`,
		userID, fixture.Email, string(hash),
	); err != nil {
		t.Fatalf("seed viewer user: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'viewer')`,
		workspaceID, userID,
	); err != nil {
		t.Fatalf("seed viewer membership: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit viewer seed: %v", err)
	}
	return fixture
}

// seedWorkspaceAdmin creates a system "member" who is an admin of the workspace.
// It exercises the non-system-admin boundary: catalog writes and global secrets
// are rejected, while workspace secrets and notification channels are allowed.
func seedWorkspaceAdmin(t *testing.T, pool *pgxpool.Pool, workspaceID uuid.UUID) viewerFixture {
	t.Helper()

	fixture := viewerFixture{
		Email:    "webui-wsadmin-" + uuid.NewString() + "@example.invalid",
		Password: "webui-wsadmin-password-" + uuid.NewString(),
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(fixture.Password), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash workspace admin password: %v", err)
	}
	userID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin workspace admin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash)
		VALUES ($1, $2, 'Web UI E2E Workspace Admin', 'member', 'active', 'local', $3)`,
		userID, fixture.Email, string(hash),
	); err != nil {
		t.Fatalf("seed workspace admin user: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'admin')`,
		workspaceID, userID,
	); err != nil {
		t.Fatalf("seed workspace admin membership: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit workspace admin seed: %v", err)
	}
	return fixture
}

// so Playwright can assert the composer is disabled on a busy session.
type approvalFixture struct {
	ApprovalID uuid.UUID
	SessionID  uuid.UUID
	Title      string
}

// multiturnFixture is a real waiting_input session with a user + assistant
// branch. It is idle (no lease, no pending turn), so the browser can append a
// follow-up and close it through the public Hub API.
type multiturnFixture struct {
	SessionID     uuid.UUID
	Title         string
	UserText      string
	AssistantText string
}

func seedMultiturnSession(t *testing.T, pool *pgxpool.Pool, workspaceID, agentID uuid.UUID) multiturnFixture {
	t.Helper()

	suffix := uuid.NewString()[:8]
	fixture := multiturnFixture{
		SessionID:     uuid.New(),
		Title:         "Web UI E2E ready " + suffix,
		UserText:      "seeded follow-up prompt " + suffix,
		AssistantText: "seeded assistant reply " + suffix,
	}
	userMessage := uuid.New()
	assistantMessage := uuid.New()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin multiturn seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// No lease, fencing token or pending turn: waiting_input means idle and the
	// Hub accepts AppendUserMessage (which sets pending_turn_at itself).
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, max_budget_usd, status, pending_turn_at)
		VALUES ($1, $2, $3, $4, 5.000000, 'waiting_input', NULL)`,
		fixture.SessionID, workspaceID, agentID, fixture.Title,
	); err != nil {
		t.Fatalf("seed multiturn session: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, role, status, created_at)
		VALUES ($1, $2, 'user', 'completed', now() - interval '2 minutes')`,
		userMessage, fixture.SessionID,
	); err != nil {
		t.Fatalf("seed multiturn user message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'text', $3)`,
		uuid.New(), userMessage, fixture.UserText,
	); err != nil {
		t.Fatalf("seed multiturn user block: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
		VALUES ($1, $2, $3, 'assistant', 'completed', now() - interval '1 minute')`,
		assistantMessage, fixture.SessionID, userMessage,
	); err != nil {
		t.Fatalf("seed multiturn assistant message: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
		VALUES ($1, $2, 0, 'text', $3)`,
		uuid.New(), assistantMessage, fixture.AssistantText,
	); err != nil {
		t.Fatalf("seed multiturn assistant block: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
		fixture.SessionID, assistantMessage,
	); err != nil {
		t.Fatalf("seed multiturn session head: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit multiturn seed: %v", err)
	}
	return fixture
}

// markSeedDeviceOffline makes the shared admin fixture device offline for this
// browser suite: the board run test requires no online execute worker so
// StartTaskSession persists a queued session instead of dispatching.
func markSeedDeviceOffline(t *testing.T, pool *pgxpool.Pool, deviceID uuid.UUID) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `UPDATE devices SET status = 'offline' WHERE id = $1`, deviceID); err != nil {
		t.Fatalf("mark seed device offline: %v", err)
	}
}

// transcriptChainFixture is a linear message branch that a checkpoint can
// truncate. The transcript recovery specs restore CheckpointID and assert that
// every client drops Texts[Keep:] and keeps Texts[:Keep].
type transcriptChainFixture struct {
	SessionID    uuid.UUID
	Title        string
	CheckpointID uuid.UUID
	Label        string
	Texts        []string
	Keep         int
}

// seedTranscriptChain inserts count chained messages and one checkpoint on the
// keep-th message (1-based), so RestoreCheckpoint rewinds the branch head to
// that message and every later message leaves the active branch.
func seedTranscriptChain(
	t *testing.T,
	pool *pgxpool.Pool,
	workspaceID, agentID uuid.UUID,
	count, keep int,
	prefix string,
) transcriptChainFixture {
	t.Helper()

	suffix := uuid.NewString()[:8]
	fixture := transcriptChainFixture{
		SessionID:    uuid.New(),
		CheckpointID: uuid.New(),
		Title:        fmt.Sprintf("Web UI E2E %s %s", prefix, suffix),
		Label:        fmt.Sprintf("%s checkpoint %s", prefix, suffix),
		Texts:        make([]string, count),
		Keep:         keep,
	}
	for i := 0; i < count; i += 1 {
		fixture.Texts[i] = fmt.Sprintf("%s message %02d %s", prefix, i+1, suffix)
	}
	messageIDs := make([]uuid.UUID, count)
	for i := range messageIDs {
		messageIDs[i] = uuid.New()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin transcript chain seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// A null execution_fencing_token keeps the session user-only so the web
	// client can restore without a device epoch it cannot obtain.
	//
	// The rows are backdated: the admin usage suite asserts that its two-hour-old
	// fixtures stay on the first page of the shared usage feed, which sorts by
	// created_at, so transcript fixtures must not crowd them out.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, title, max_budget_usd, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 5.000000, 'active', now() - interval '30 days', now() - interval '30 days')`,
		fixture.SessionID, workspaceID, agentID, fixture.Title,
	); err != nil {
		t.Fatalf("seed transcript chain session: %v", err)
	}
	for i := 0; i < count; i += 1 {
		role := "assistant"
		if i%2 == 1 {
			role = "user"
		}
		var parent any
		if i > 0 {
			parent = messageIDs[i-1]
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, parent_id, role, status, created_at)
			VALUES ($1, $2, $3, $4, 'completed', now() - interval '30 days' + ($5 * interval '1 second'))`,
			messageIDs[i], fixture.SessionID, parent, role, i,
		); err != nil {
			t.Fatalf("seed transcript chain message %d: %v", i, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, content)
			VALUES ($1, $2, 0, 'text', $3)`,
			uuid.New(), messageIDs[i], fixture.Texts[i],
		); err != nil {
			t.Fatalf("seed transcript chain block %d: %v", i, err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
		fixture.SessionID, messageIDs[count-1],
	); err != nil {
		t.Fatalf("seed transcript chain head: %v", err)
	}
	checkpointMessage := messageIDs[keep-1]
	if _, err := tx.Exec(ctx, `
		INSERT INTO checkpoints (
			id, workspace_id, session_id, message_id, label, git_branch_name, git_head_sha, git_tree_sha
		) VALUES ($1, $2, $3, $4, $5, 'e2e/chain', $6, $7)`,
		fixture.CheckpointID, workspaceID, fixture.SessionID, checkpointMessage, fixture.Label,
		strings.Repeat("d", 40), strings.Repeat("e", 40),
	); err != nil {
		t.Fatalf("seed transcript chain checkpoint: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit transcript chain seed: %v", err)
	}
	return fixture
}
