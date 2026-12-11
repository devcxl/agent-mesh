// Package real_e2e runs one real Agent-Mesh task against built binaries,
// PostgreSQL/pgvector, and a local OpenAI-compatible model stub.
//
// The suite is opt-in: it skips unless AGENT_MESH_REAL_E2E=1 and DATABASE_URL
// point at a disposable PostgreSQL server (the role must be allowed to create
// databases). Normal CI therefore never pays for the process/binary setup.
package real_e2e

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const (
	realE2EEnv       = "AGENT_MESH_REAL_E2E"
	artifactsEnv     = "AGENT_MESH_REAL_E2E_ARTIFACTS"
	keepArtifactsEnv = "AGENT_MESH_REAL_E2E_KEEP_ARTIFACTS"
	appRole          = "agent_mesh_app"
	appRolePassword  = "agent_mesh_app"
)

type harness struct {
	t           *testing.T
	repoRoot    string
	tempDir     string
	artifacts   string
	keepTemp    bool
	adminDSN    string
	dbName      string
	dbAdminDSN  string
	dbAppDSN    string
	adminPool   *pgxpool.Pool
	procs       []*managedProcess
	logs        map[string]string
	secretTaint []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	if strings.TrimSpace(os.Getenv(realE2EEnv)) != "1" {
		t.Skipf("%s=1 is required to run the real-binary E2E suite", realE2EEnv)
	}
	adminDSN := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if adminDSN == "" {
		t.Skip("DATABASE_URL is required; point it at a disposable PostgreSQL server with pgvector")
	}

	tempDir, err := os.MkdirTemp("", "agent-mesh-real-e2e-")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}

	h := &harness{
		t:         t,
		repoRoot:  findRepoRoot(t),
		tempDir:   tempDir,
		artifacts: strings.TrimSpace(os.Getenv(artifactsEnv)),
		keepTemp:  strings.TrimSpace(os.Getenv(keepArtifactsEnv)) == "1",
		adminDSN:  adminDSN,
		logs:      make(map[string]string),
	}
	t.Cleanup(h.cleanup)
	return h
}

func (h *harness) cleanup() {
	h.t.Helper()
	h.stopAll()
	if h.t.Failed() {
		h.reportArtifacts()
	}
	if h.adminPool != nil {
		h.adminPool.Close()
		h.adminPool = nil
	}
	h.dropDatabase()
	if h.keepTemp {
		h.t.Logf("real E2E temp dir kept: %s", h.tempDir)
		return
	}
	if err := os.RemoveAll(h.tempDir); err != nil {
		h.t.Logf("remove temp dir %s: %v", h.tempDir, err)
	}
}

// ---- PostgreSQL -----------------------------------------------------------

// createDatabase creates a uniquely named database and returns its admin DSN.
// The source DATABASE_URL is only used to issue CREATE DATABASE and DROP.
func (h *harness) createDatabase() {
	h.t.Helper()

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		h.t.Fatalf("generate database suffix: %v", err)
	}
	h.dbName = "agent_mesh_e2e_" + hex.EncodeToString(suffix)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, h.adminDSN)
	if err != nil {
		h.t.Fatalf("connect to DATABASE_URL: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	stmt := "CREATE DATABASE " + pgx.Identifier{h.dbName}.Sanitize()
	if _, err := conn.Exec(ctx, stmt); err != nil {
		h.t.Fatalf("create disposable database %s: %v", h.dbName, err)
	}

	h.dbAdminDSN = dsnWithDatabase(h.t, h.adminDSN, h.dbName)
	h.dbAppDSN = dsnWithCredentials(h.t, h.dbAdminDSN, appRole, appRolePassword)
	h.secretTaint = append(h.secretTaint, h.adminDSN, h.dbAdminDSN, h.dbAppDSN)
}

func (h *harness) openAdminPool() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, h.dbAdminDSN)
	if err != nil {
		h.t.Fatalf("open disposable database pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		h.t.Fatalf("ping disposable database: %v", err)
	}
	h.adminPool = pool
}

// migrate runs the repository's goose migrations to the current version. Goose
// is used as a library so the opt-in suite has no external migration binary.
func (h *harness) migrate() {
	h.t.Helper()

	dir := filepath.Join(h.repoRoot, "sql", "migrations")
	db, err := sql.Open("pgx", h.dbAdminDSN)
	if err != nil {
		h.t.Fatalf("open migration database: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := goose.SetDialect("postgres"); err != nil {
		h.t.Fatalf("set goose dialect: %v", err)
	}
	goose.SetLogger(goose.NopLogger())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := goose.UpContext(ctx, db, dir); err != nil {
		h.t.Fatalf("run goose migrations from %s: %v", dir, err)
	}
}

// provisionAppRole creates the NOSUPERUSER NOBYPASSRLS Hub runtime role and
// grants it the same DML surface documented in docs/ops/self-hosting.md. The
// Hub process connects as this role, so FORCE ROW LEVEL SECURITY actually runs.
func (h *harness) provisionAppRole() {
	h.t.Helper()

	if h.adminPool == nil {
		h.t.Fatal("provisionAppRole requires an open admin pool")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	roleSQL := fmt.Sprintf(`DO $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN
		CREATE ROLE %[1]s LOGIN PASSWORD '%[2]s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
	ELSE
		ALTER ROLE %[1]s WITH LOGIN PASSWORD '%[2]s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
	END IF;
END $$;`, appRole, appRolePassword)
	if _, err := h.adminPool.Exec(ctx, roleSQL); err != nil {
		h.t.Fatalf("provision %s role: %v", appRole, err)
	}

	grants := []string{
		fmt.Sprintf("GRANT USAGE ON SCHEMA public TO %s", appRole),
		fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %s", appRole),
		fmt.Sprintf("GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %s", appRole),
		fmt.Sprintf("GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO %s", appRole),
	}
	for _, stmt := range grants {
		if _, err := h.adminPool.Exec(ctx, stmt); err != nil {
			h.t.Fatalf("grant %s: %v", appRole, err)
		}
	}

	var extVersion string
	if err := h.adminPool.QueryRow(ctx,
		`SELECT extversion FROM pg_extension WHERE extname = 'vector'`).Scan(&extVersion); err != nil || extVersion == "" {
		h.t.Fatalf("pgvector extension is not installed (version=%q err=%v)", extVersion, err)
	}

	conn, err := pgx.Connect(ctx, h.dbAppDSN)
	if err != nil {
		h.t.Fatalf("connect as %s: %v", appRole, err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var (
		currentUser string
		rolSuper    bool
		rolBypass   bool
	)
	if err := conn.QueryRow(ctx,
		`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`,
	).Scan(&currentUser, &rolSuper, &rolBypass); err != nil {
		h.t.Fatalf("verify %s attributes: %v", appRole, err)
	}
	if currentUser != appRole || rolSuper || rolBypass {
		h.t.Fatalf("runtime role = %s super=%v bypassrls=%v, want %s NOSUPERUSER NOBYPASSRLS",
			currentUser, rolSuper, rolBypass, appRole)
	}
}

func (h *harness) dropDatabase() {
	if h.dbName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, h.adminDSN)
	if err != nil {
		h.t.Logf("drop disposable database: connect: %v", err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()

	_, _ = conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = $1 AND pid <> pg_backend_pid()`, h.dbName)
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{h.dbName}.Sanitize()); err != nil {
		h.t.Logf("drop disposable database %s: %v", h.dbName, err)
	}
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 8; i++ {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.Contains(string(data), "module github.com/devcxl/agent-mesh") {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not find repository root (go.mod with module github.com/devcxl/agent-mesh)")
	return ""
}
