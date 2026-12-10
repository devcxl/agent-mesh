// Package cache is the desktop app's read-only offline snapshot store.
//
// It keeps the last board, the tasks in it, the pending approvals and the SSE
// cursor of each session in a SQLite database (modernc.org/sqlite, pure Go, no
// cgo). The schema is versioned with PRAGMA user_version; migrations are
// additive and refused when the file is newer than this binary.
//
// "Read-only" in the architecture doc means the UI cannot write to the Hub
// while offline. The cache itself is written only from live Hub snapshots and
// can be opened with Open(..., Options{ReadOnly: true}) so a future reader
// cannot mutate it.
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// SchemaVersion is the version this binary writes and reads.
const SchemaVersion = 1

var (
	// ErrNoSnapshot reports that the cache has no data for the requested key.
	ErrNoSnapshot = errors.New("cache: no cached snapshot")
	// ErrReadOnly reports a write attempted on a read-only store.
	ErrReadOnly = errors.New("cache: store is read-only")
	// ErrSchemaTooNew reports a cache file written by a newer app.
	ErrSchemaTooNew = errors.New("cache: schema is newer than this app")
)

// Options configures Open.
type Options struct {
	ReadOnly bool
	Now      func() time.Time
}

// Store is an open snapshot cache.
type Store struct {
	db       *sql.DB
	readOnly bool
	now      func() time.Time
}

// Open opens (and, unless read-only, creates) the cache at path.
func Open(path string, opts Options) (*Store, error) {
	if path == "" {
		return nil, errors.New("cache: path is required")
	}
	if opts.ReadOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)"
	if opts.ReadOnly {
		dsn = "file:" + path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("cache: open: %w", err)
	}
	// One writer at a time; SQLite serializes writes anyway and the desktop
	// only has one app instance thanks to the single-instance lock.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, readOnly: opts.ReadOnly, now: now}
	if err := s.init(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenDefault opens the cache below dir, creating dir when needed.
func OpenDefault(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cache: create dir: %w", err)
	}
	return Open(filepath.Join(dir, "desktop-cache.db"), opts)
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// ReadOnly reports whether the store refuses writes.
func (s *Store) ReadOnly() bool { return s.readOnly }

// Clear deletes every cached board, approval, task and session cursor. Logout
// calls it so a different account on the same machine never sees the previous
// user's workspace data.
func (s *Store) Clear(ctx context.Context) error {
	if err := s.writable(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cache: begin clear: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"boards", "tasks", "approvals", "session_cursors"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return fmt.Errorf("cache: clear %s: %w", table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cache: commit clear: %w", err)
	}
	return nil
}

func (s *Store) init(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("cache: read schema version: %w", err)
	}
	if version > SchemaVersion {
		return fmt.Errorf("%w: file %d, app %d", ErrSchemaTooNew, version, SchemaVersion)
	}
	if s.readOnly {
		if version != SchemaVersion {
			return fmt.Errorf("cache: read-only file has schema %d, want %d", version, SchemaVersion)
		}
		return nil
	}
	if version == SchemaVersion {
		return nil
	}
	if err := s.migrate(ctx, version); err != nil {
		return err
	}
	return nil
}

func (s *Store) migrate(ctx context.Context, from int) error {
	if from == 0 {
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS boards (
				workspace_id TEXT PRIMARY KEY,
				board_id TEXT NOT NULL DEFAULT '',
				name TEXT NOT NULL DEFAULT '',
				snapshot_json BLOB NOT NULL,
				saved_at TEXT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS tasks (
				id TEXT PRIMARY KEY,
				workspace_id TEXT NOT NULL,
				column_id TEXT NOT NULL,
				ordinal INTEGER NOT NULL,
				payload_json BLOB NOT NULL,
				saved_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS tasks_workspace ON tasks(workspace_id, column_id, ordinal)`,
			`CREATE TABLE IF NOT EXISTS approvals (
				id TEXT PRIMARY KEY,
				workspace_id TEXT NOT NULL,
				session_id TEXT NOT NULL,
				status TEXT NOT NULL,
				payload_json BLOB NOT NULL,
				saved_at TEXT NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS approvals_workspace ON approvals(workspace_id, status)`,
			`CREATE TABLE IF NOT EXISTS session_cursors (
				session_id TEXT PRIMARY KEY,
				last_event_id TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("cache: begin migration: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("cache: create schema: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
			return fmt.Errorf("cache: set schema version: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("cache: commit migration: %w", err)
		}
		return nil
	}
	return fmt.Errorf("cache: no migration from schema %d", from)
}

// SchemaVersion reads the file's schema version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("cache: read schema version: %w", err)
	}
	return version, nil
}

func (s *Store) writable() error {
	if s.readOnly {
		return ErrReadOnly
	}
	return nil
}

// SaveBoard stores the board snapshot and its tasks in one transaction.
func (s *Store) SaveBoard(ctx context.Context, snap hubclient.BoardSnapshot) error {
	if err := s.writable(); err != nil {
		return err
	}
	if snap.WorkspaceID == "" {
		return errors.New("cache: board snapshot has no workspace id")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("cache: encode board: %w", err)
	}
	stamp := s.now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cache: begin board save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO boards (workspace_id, board_id, name, snapshot_json, saved_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(workspace_id) DO UPDATE SET
			board_id = excluded.board_id,
			name = excluded.name,
			snapshot_json = excluded.snapshot_json,
			saved_at = excluded.saved_at`,
		snap.WorkspaceID, snap.BoardID, snap.BoardName, raw, stamp); err != nil {
		return fmt.Errorf("cache: save board: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE workspace_id = ?`, snap.WorkspaceID); err != nil {
		return fmt.Errorf("cache: clear tasks: %w", err)
	}
	for i, task := range snap.Tasks {
		payload, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("cache: encode task: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks (id, workspace_id, column_id, ordinal, payload_json, saved_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				workspace_id = excluded.workspace_id,
				column_id = excluded.column_id,
				ordinal = excluded.ordinal,
				payload_json = excluded.payload_json,
				saved_at = excluded.saved_at`,
			task.ID, snap.WorkspaceID, task.ColumnID, i, payload, stamp); err != nil {
			return fmt.Errorf("cache: save task: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cache: commit board save: %w", err)
	}
	return nil
}

// LoadBoard returns the cached board snapshot.
func (s *Store) LoadBoard(ctx context.Context, workspaceID string) (hubclient.BoardSnapshot, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT snapshot_json FROM boards WHERE workspace_id = ?`, workspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return hubclient.BoardSnapshot{}, ErrNoSnapshot
	}
	if err != nil {
		return hubclient.BoardSnapshot{}, fmt.Errorf("cache: load board: %w", err)
	}
	var snap hubclient.BoardSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return hubclient.BoardSnapshot{}, fmt.Errorf("cache: decode board: %w", err)
	}
	return snap, nil
}

// ListTasks returns the cached tasks of a workspace in board order.
func (s *Store) ListTasks(ctx context.Context, workspaceID string) ([]hubclient.BoardTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT payload_json FROM tasks
		WHERE workspace_id = ?
		ORDER BY column_id ASC, ordinal ASC`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("cache: list tasks: %w", err)
	}
	defer rows.Close()
	var out []hubclient.BoardTask
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("cache: scan task: %w", err)
		}
		var task hubclient.BoardTask
		if err := json.Unmarshal(raw, &task); err != nil {
			return nil, fmt.Errorf("cache: decode task: %w", err)
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

// ListWorkspaceIDs returns the workspace ids that have a cached board, so a
// launch without network can still show the last snapshots.
func (s *Store) ListWorkspaceIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT workspace_id FROM boards ORDER BY saved_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("cache: list workspace ids: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("cache: scan workspace id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SaveApprovals replaces the cached pending approvals for a workspace.
func (s *Store) SaveApprovals(ctx context.Context, workspaceID string, items []hubclient.Approval) error {
	if err := s.writable(); err != nil {
		return err
	}
	stamp := s.now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cache: begin approvals save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM approvals WHERE workspace_id = ?`, workspaceID); err != nil {
		return fmt.Errorf("cache: clear approvals: %w", err)
	}
	for _, a := range items {
		payload, err := json.Marshal(a)
		if err != nil {
			return fmt.Errorf("cache: encode approval: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO approvals (id, workspace_id, session_id, status, payload_json, saved_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				workspace_id = excluded.workspace_id,
				session_id = excluded.session_id,
				status = excluded.status,
				payload_json = excluded.payload_json,
				saved_at = excluded.saved_at`,
			a.ID, workspaceID, a.SessionID, a.Status, payload, stamp); err != nil {
			return fmt.Errorf("cache: save approval: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cache: commit approvals save: %w", err)
	}
	return nil
}

// LoadApprovals returns cached approvals for a workspace, newest first.
func (s *Store) LoadApprovals(ctx context.Context, workspaceID string) ([]hubclient.Approval, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT payload_json FROM approvals
		WHERE workspace_id = ?
		ORDER BY saved_at DESC, id ASC`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("cache: load approvals: %w", err)
	}
	defer rows.Close()
	var out []hubclient.Approval
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("cache: scan approval: %w", err)
		}
		var a hubclient.Approval
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("cache: decode approval: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SaveSessionCursor records the last SSE event id seen for a session, so a
// relaunch resumes with Last-Event-ID instead of replaying the whole snapshot.
func (s *Store) SaveSessionCursor(ctx context.Context, sessionID, lastEventID string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if sessionID == "" {
		return errors.New("cache: session id is required")
	}
	stamp := s.now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO session_cursors (session_id, last_event_id, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			last_event_id = excluded.last_event_id,
			updated_at = excluded.updated_at`,
		sessionID, lastEventID, stamp); err != nil {
		return fmt.Errorf("cache: save session cursor: %w", err)
	}
	return nil
}

// LoadSessionCursor returns the last SSE event id for a session.
func (s *Store) LoadSessionCursor(ctx context.Context, sessionID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT last_event_id FROM session_cursors WHERE session_id = ?`, sessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoSnapshot
	}
	if err != nil {
		return "", fmt.Errorf("cache: load session cursor: %w", err)
	}
	return id, nil
}
