package orchestrator

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var _ taskv1connect.TaskBoardServiceHandler = (*BoardService)(nil)

const (
	defaultPageSize              = 50
	maxPageSize                  = 200
	defaultSessionTimeoutSeconds = int32(300)
	defaultMaxAutoRetries        = int32(3)
	defaultAutoRetryCooldown     = 30 * time.Second
	defaultBoardIdempotencyTTL   = 24 * time.Hour
	defaultMaxTitleLen           = 255
)

var (
	ErrBoardNotFound         = errors.New("orchestrator: task board not found")
	ErrTaskNotFound          = errors.New("orchestrator: task not found")
	ErrColumnNotFound        = errors.New("orchestrator: task column not found")
	ErrWIPLimitExceeded      = errors.New("orchestrator: target column WIP limit reached")
	ErrIdempotencyConflict   = errors.New("orchestrator: idempotency key reused with different payload")
	ErrIdempotencyInProgress = errors.New("orchestrator: idempotent request in progress")
)

type scopeCtxKey struct{}

// WithScope attaches a db.Scope to ctx (useful for tests or non-interceptor callers).
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeCtxKey{}, scope)
}

// ScopeFromContext extracts a db.Scope from auth.ScopeFromContext or orchestrator.WithScope.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	if s, ok := auth.ScopeFromContext(ctx); ok {
		return s, true
	}
	s, ok := ctx.Value(scopeCtxKey{}).(db.Scope)
	return s, ok
}

// ScopeExtractor resolves the authenticated db.Scope from ctx.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

// PrincipalExtractor resolves the authenticated auth.Principal from ctx.
type PrincipalExtractor func(ctx context.Context) (auth.Principal, bool)

// BoardServiceOption configures BoardService.
type BoardServiceOption func(*BoardService)

// WithBoardEventPublisher injects an external BoardEventPublisher (e.g. gateway.PubSub).
func WithBoardEventPublisher(pub BoardEventPublisher) BoardServiceOption {
	return func(s *BoardService) {
		if pub != nil {
			s.publisher = pub
		}
	}
}

// WithBoardScopeExtractor overrides how db.Scope is extracted from ctx.
func WithBoardScopeExtractor(fn ScopeExtractor) BoardServiceOption {
	return func(s *BoardService) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// WithBoardPrincipalExtractor overrides how auth.Principal is extracted from ctx.
func WithBoardPrincipalExtractor(fn PrincipalExtractor) BoardServiceOption {
	return func(s *BoardService) {
		if fn != nil {
			s.principalExtractor = fn
		}
	}
}

// WithBoardClock overrides time.Now on BoardService (for deterministic tests).
func WithBoardClock(now func() time.Time) BoardServiceOption {
	return func(s *BoardService) {
		if now != nil {
			s.now = now
		}
	}
}

// WithBoardDependencyService injects the dependency DAG service used to gate
// task starts and to audit explicit overrides (issue #22).
func WithBoardDependencyService(deps *DepsService) BoardServiceOption {
	return func(s *BoardService) {
		if deps != nil {
			s.deps = deps
		}
	}
}

// WithBoardTaskChangeHook installs a post-commit callback fired after a task is
// created or updated. It is used to enqueue tag classification fail-open; the
// callback must never block the RPC path and must handle its own errors.
func WithBoardTaskChangeHook(fn func(ctx context.Context, taskID uuid.UUID, trigger string)) BoardServiceOption {
	return func(s *BoardService) {
		if fn != nil {
			s.onTaskChanged = fn
		}
	}
}

// BoardAutomationConfig mirrors task_boards.automation JSONB policy.
type BoardAutomationConfig struct {
	AutoStartOnReady          bool   `json:"auto_start_on_ready"`
	AutoMoveOnSessionStart    *bool  `json:"auto_move_on_session_start,omitempty"`
	AutoMoveOnSessionComplete *bool  `json:"auto_move_on_session_complete,omitempty"`
	CompletionColumn          string `json:"completion_column,omitempty"`
	FailureColumn             string `json:"failure_column,omitempty"`
	MaxAutoRetries            *int32 `json:"max_auto_retries,omitempty"`
	AutoRetryCooldownSeconds  *int32 `json:"auto_retry_cooldown_seconds,omitempty"`
}

func (c BoardAutomationConfig) shouldAutoMoveOnSessionStart() bool {
	if c.AutoMoveOnSessionStart == nil {
		return true
	}
	return *c.AutoMoveOnSessionStart
}

func (c BoardAutomationConfig) shouldAutoMoveOnSessionComplete() bool {
	if c.AutoMoveOnSessionComplete == nil {
		return true
	}
	return *c.AutoMoveOnSessionComplete
}

func (c BoardAutomationConfig) effectiveCompletionColumn() string {
	if s := strings.TrimSpace(c.CompletionColumn); s != "" {
		return s
	}
	return "review"
}

func (c BoardAutomationConfig) effectiveFailureColumn() string {
	if s := strings.TrimSpace(c.FailureColumn); s != "" {
		return s
	}
	return "ready"
}

func (c BoardAutomationConfig) effectiveMaxAutoRetries() int32 {
	if c.MaxAutoRetries != nil && *c.MaxAutoRetries >= 0 {
		return *c.MaxAutoRetries
	}
	return defaultMaxAutoRetries
}

func (c BoardAutomationConfig) effectiveAutoRetryCooldown() time.Duration {
	if c.AutoRetryCooldownSeconds != nil && *c.AutoRetryCooldownSeconds >= 0 {
		return time.Duration(*c.AutoRetryCooldownSeconds) * time.Second
	}
	return defaultAutoRetryCooldown
}

// BoardActor identifies who triggered a board mutation (human user, device/agent, or internal system).
type BoardActor struct {
	ActorType taskv1.ActorType
	UserID    *uuid.UUID
	DeviceID  *uuid.UUID
	AgentID   *uuid.UUID
}

// SystemActor constructs a BoardActor representing internal hub automation.
func SystemActor() BoardActor {
	return BoardActor{ActorType: taskv1.ActorType_ACTOR_TYPE_SYSTEM}
}

// PendingBoardEvent represents an event ready to be published to BoardEventPublisher after tx commit.
// Payload carries a pre-encoded {type,data} JSON envelope for typed board
// deltas (dependency/review events, issue #44) that do not fit the proto oneof;
// when set, Response is ignored.
type PendingBoardEvent struct {
	Kind     string
	Cursor   protocol.Cursor
	Response *taskv1.SubscribeBoardEventsResponse
	Payload  json.RawMessage
}

// BoardService implements taskv1connect.TaskBoardServiceHandler and exposes transactional
// helpers for builtin control-plane tools and lifecycle automation.
type BoardService struct {
	pool               *pgxpool.Pool
	publisher          BoardEventPublisher
	scopeExtractor     ScopeExtractor
	principalExtractor PrincipalExtractor
	now                func() time.Time
	deps               *DepsService
	onTaskChanged      func(ctx context.Context, taskID uuid.UUID, trigger string)
}

// NewBoardService constructs a BoardService backed by pool.
func NewBoardService(pool *pgxpool.Pool, opts ...BoardServiceOption) (*BoardService, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	s := &BoardService{
		pool:               pool,
		publisher:          NewInMemoryBoardEventPublisher(defaultSubscriberBuffer),
		scopeExtractor:     ScopeFromContext,
		principalExtractor: auth.PrincipalFromContext,
		now:                time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// Publisher returns the configured BoardEventPublisher.
func (s *BoardService) Publisher() BoardEventPublisher {
	return s.publisher
}

type canonicalColumnDef struct {
	Name      string
	Category  string
	Position  string
	IsDefault bool
}

var canonicalDefaultColumns = []canonicalColumnDef{
	{Name: "Backlog", Category: "backlog", Position: "1000", IsDefault: false},
	{Name: "Ready", Category: "ready", Position: "2000", IsDefault: true},
	{Name: "In Progress", Category: "active", Position: "3000", IsDefault: false},
	{Name: "Review", Category: "review", Position: "4000", IsDefault: false},
	{Name: "Done", Category: "done", Position: "5000", IsDefault: false},
}

// EnsureDefaultBoardTx idempotently creates the workspace's canonical 5-column Kanban board
// matching #8 (Backlog/backlog 1000, Ready/ready 2000 is_default=true, In Progress/active 3000,
// Review/review 4000, Done/done 5000).
func EnsureDefaultBoardTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) (uuid.UUID, error) {
	if workspaceID == uuid.Nil {
		return uuid.Nil, errors.New("orchestrator: workspace_id must not be nil")
	}

	var boardID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM task_boards WHERE workspace_id = $1`, workspaceID).Scan(&boardID)
	if err == nil {
		return boardID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("lookup task board: %w", err)
	}

	candidateID := newUUIDv7()
	err = tx.QueryRow(ctx, `
		INSERT INTO task_boards (id, workspace_id, name, automation)
		VALUES ($1, $2, 'Task Board', '{}'::jsonb)
		ON CONFLICT (workspace_id) DO NOTHING
		RETURNING id`,
		candidateID, workspaceID,
	).Scan(&boardID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `SELECT id FROM task_boards WHERE workspace_id = $1`, workspaceID).Scan(&boardID); err != nil {
			return uuid.Nil, fmt.Errorf("lookup concurrent task board: %w", err)
		}
		return boardID, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert task board: %w", err)
	}

	for _, col := range canonicalDefaultColumns {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
			VALUES ($1, $2, $3, $4, $5, $6::numeric(20,10), $7)`,
			newUUIDv7(), boardID, workspaceID, col.Name, col.Category, col.Position, col.IsDefault,
		); err != nil {
			return uuid.Nil, fmt.Errorf("insert canonical column %q: %w", col.Name, err)
		}
	}
	return boardID, nil
}

// SortColumnIDsForLock deduplicates and sorts column UUIDs in ascending canonical byte order
// so all multi-column MoveTask transactions acquire row locks in deterministic order.
func SortColumnIDsForLock(ids ...uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id == uuid.Nil {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int {
		for i := 0; i < len(a); i++ {
			if a[i] < b[i] {
				return -1
			}
			if a[i] > b[i] {
				return 1
			}
		}
		return 0
	})
	return out
}

// GetBoard returns the workspace's board, columns (ordered by position, id), and active tags.
func (s *BoardService) GetBoard(
	ctx context.Context,
	req *connect.Request[taskv1.GetBoardRequest],
) (*connect.Response[taskv1.GetBoardResponse], error) {
	scope, _, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.GetBoardResponse
	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, err = getBoardTx(ctx, tx, *scope.WorkspaceID)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	return connect.NewResponse(resp), nil
}

// ListTasks lists tasks on the workspace's board ordered by (position ASC, id ASC).
func (s *BoardService) ListTasks(
	ctx context.Context,
	req *connect.Request[taskv1.ListTasksRequest],
) (*connect.Response[taskv1.ListTasksResponse], error) {
	scope, _, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.ListTasksResponse
	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, err = s.ListTasksTx(ctx, tx, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	return connect.NewResponse(resp), nil
}

// ListTasksTx executes ListTasks inside an existing scoped transaction.
func (s *BoardService) ListTasksTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	msg *taskv1.ListTasksRequest,
) (*taskv1.ListTasksResponse, error) {
	var colID *uuid.UUID
	if msg.ColumnId != nil && strings.TrimSpace(*msg.ColumnId) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(*msg.ColumnId))
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid column_id"))
		}
		colID = &parsed
	}

	tagIDs := make([]uuid.UUID, 0, len(msg.GetTagIds()))
	for _, raw := range msg.GetTagIds() {
		parsed, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid tag_id"))
		}
		tagIDs = append(tagIDs, parsed)
	}

	pageSize := normalizePageSize(msg.GetPageSize())
	offset, err := decodePageOffset(msg.GetPageToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	rows, err := tx.Query(ctx, `
		SELECT
			t.id, t.board_id, t.workspace_id, t.column_id, t.title, t.description,
			t.priority, t.position, t.assignee_agent_id, t.worktree_id, t.active_session_id,
			t.parent_task_id, t.preferred_device_id, t.review_note, t.auto_retry_count,
			t.last_auto_failed_at, t.due_at, t.metadata, t.archived_at, t.created_at, t.updated_at
		FROM tasks t
		WHERE t.workspace_id = $1
		  AND ($2::uuid IS NULL OR t.column_id = $2::uuid)
		  AND ($3::boolean OR t.archived_at IS NULL)
		  AND (
			  cardinality($4::uuid[]) = 0
			  OR EXISTS (
				  SELECT 1 FROM task_tag_links ttl
				  WHERE ttl.task_id = t.id AND ttl.tag_id = ANY($4::uuid[])
			  )
		  )
		ORDER BY t.position ASC, t.id ASC
		LIMIT $5 OFFSET $6`,
		workspaceID, colID, msg.GetIncludeArchived(), tagIDs, pageSize+1, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tasks := make([]*taskv1.Task, 0)
	taskUUIDs := make([]uuid.UUID, 0)
	for rows.Next() {
		pbTask, taskID, err := scanTaskRow(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, pbTask)
		taskUUIDs = append(taskUUIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var nextToken string
	if len(tasks) > pageSize {
		tasks = tasks[:pageSize]
		taskUUIDs = taskUUIDs[:pageSize]
		nextToken = encodePageOffset(offset + pageSize)
	}

	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, tasks, taskUUIDs); err != nil {
		return nil, err
	}

	return &taskv1.ListTasksResponse{
		Tasks:         tasks,
		NextPageToken: nextToken,
	}, nil
}

// CreateTask creates a new task card on the workspace's board.
func (s *BoardService) CreateTask(
	ctx context.Context,
	req *connect.Request[taskv1.CreateTaskRequest],
) (*connect.Response[taskv1.CreateTaskResponse], error) {
	scope, actor, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.CreateTaskResponse
	var pending []PendingBoardEvent
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, pending, err = s.CreateTaskTx(ctx, tx, actor, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	s.PublishEvents(ctx, *scope.WorkspaceID, pending)
	s.notifyTaskChanged(ctx, resp.GetTask().GetId(), TaskChangeTriggerCreated)
	return connect.NewResponse(resp), nil
}

// CreateTaskTx creates a task inside an existing scoped transaction.
func (s *BoardService) CreateTaskTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	msg *taskv1.CreateTaskRequest,
) (*taskv1.CreateTaskResponse, []PendingBoardEvent, error) {
	title := strings.TrimSpace(msg.GetTitle())
	if title == "" {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("title is required"))
	}
	if len(title) > defaultMaxTitleLen {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("title exceeds %d characters", defaultMaxTitleLen))
	}

	redactedTitle, _ := protocol.DefaultRedactor.RedactText(title)
	var redactedDesc *string
	if msg.GetDescription() != "" {
		d, _ := protocol.DefaultRedactor.RedactText(msg.GetDescription())
		redactedDesc = &d
	}

	priority, err := taskPriorityFromProto(msg.GetPriority())
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	metaBytes, err := normalizeAndRedactJSON(msg.GetMetadataJson(), "metadata_json")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	assigneeID, err := parseOptionalUUID(msg.GetAssigneeAgentId(), "assignee_agent_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	worktreeID, err := parseOptionalUUID(msg.GetWorktreeId(), "worktree_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	preferredDevID, err := parseOptionalUUID(msg.GetPreferredDeviceId(), "preferred_device_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	parentTaskID, err := parseOptionalUUID(msg.GetParentTaskId(), "parent_task_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	tagIDs := make([]uuid.UUID, 0, len(msg.GetTagIds()))
	for _, raw := range msg.GetTagIds() {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || id == uuid.Nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid tag_id"))
		}
		tagIDs = append(tagIDs, id)
	}

	var dueAt *time.Time
	if msg.GetDueAt() != nil {
		t := msg.GetDueAt().AsTime().UTC()
		dueAt = &t
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if idemKey != "" {
		cached := &taskv1.CreateTaskResponse{}
		replayed, err := s.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "board.create_task", msg, cached)
		if err != nil {
			return nil, nil, err
		}
		if replayed {
			return cached, nil, nil
		}
	}

	boardID, err := EnsureDefaultBoardTx(ctx, tx, workspaceID)
	if err != nil {
		return nil, nil, err
	}

	var col columnRow
	if rawCol := strings.TrimSpace(msg.GetColumnId()); rawCol != "" {
		cid, err := uuid.Parse(rawCol)
		if err != nil || cid == uuid.Nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid column_id"))
		}
		locked, err := lockColumnsTx(ctx, tx, boardID, cid)
		if err != nil {
			return nil, nil, err
		}
		var ok bool
		col, ok = locked[cid]
		if !ok {
			return nil, nil, connect.NewError(connect.CodeNotFound, ErrColumnNotFound)
		}
	} else {
		var defaultColID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM task_columns WHERE board_id = $1 AND is_default = true LIMIT 1`,
			boardID,
		).Scan(&defaultColID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, connect.NewError(connect.CodeNotFound, ErrColumnNotFound)
			}
			return nil, nil, err
		}
		locked, err := lockColumnsTx(ctx, tx, boardID, defaultColID)
		if err != nil {
			return nil, nil, err
		}
		col = locked[defaultColID]
	}

	// Compute position (explicit or append at end) with collision detection.
	existing, err := listColumnTaskPositionsForUpdateTx(ctx, tx, col.ID)
	if err != nil {
		return nil, nil, err
	}

	newTaskID := newUUIDv7()
	pos, rebalancedUpdates, _, err := computeCreatePosition(existing, msg.GetPosition())
	if err != nil {
		return nil, nil, err
	}
	for _, upd := range rebalancedUpdates {
		if _, err := tx.Exec(ctx,
			`UPDATE tasks SET position = $3 WHERE id = $1 AND workspace_id = $2`,
			upd.TaskID, workspaceID, upd.Position.ToPGNumeric(),
		); err != nil {
			return nil, nil, err
		}
	}

	row := tx.QueryRow(ctx, `
		INSERT INTO tasks (
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, parent_task_id, preferred_device_id,
			created_by_user_id, created_by_device_id, due_at, metadata
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $15, $16
		)
		RETURNING
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, active_session_id, parent_task_id, preferred_device_id,
			review_note, auto_retry_count, last_auto_failed_at, due_at, metadata,
			archived_at, created_at, updated_at`,
		newTaskID, boardID, workspaceID, col.ID, redactedTitle, redactedDesc, priority, pos.ToPGNumeric(),
		assigneeID, worktreeID, parentTaskID, preferredDevID,
		actor.UserID, actor.DeviceID, dueAt, metaBytes,
	)
	pbTask, _, err := scanTaskRow(row)
	if err != nil {
		return nil, nil, err
	}

	tagSource := "user"
	if actor.ActorType == taskv1.ActorType_ACTOR_TYPE_AGENT {
		tagSource = "agent"
	}
	for _, tagID := range tagIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_tag_links (task_id, tag_id, workspace_id, source, assigned_by_user_id, assigned_by_agent_id)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (task_id, tag_id) DO NOTHING`,
			newTaskID, tagID, workspaceID, tagSource, actor.UserID, actor.AgentID,
		); err != nil {
			return nil, nil, err
		}
	}
	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, []*taskv1.Task{pbTask}, []uuid.UUID{newTaskID}); err != nil {
		return nil, nil, err
	}

	evPayload, _ := json.Marshal(map[string]any{
		"column_id": col.ID.String(),
		"position":  pos.String(),
		"title":     redactedTitle,
	})
	evtProto, evtCursor, err := insertTaskEventTx(ctx, tx, workspaceID, newTaskID, actor, taskv1.TaskEventType_TASK_EVENT_TYPE_CREATED, nil, &col.ID, evPayload)
	if err != nil {
		return nil, nil, err
	}

	resp := &taskv1.CreateTaskResponse{Task: pbTask}
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}

	pending := []PendingBoardEvent{
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
					TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pbTask},
				},
			},
		},
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
					TaskEvent: &taskv1.TaskEventAdded{Event: evtProto},
				},
			},
		},
	}
	return resp, pending, nil
}

// UpdateTask updates mutable task fields on an existing task.
func (s *BoardService) UpdateTask(
	ctx context.Context,
	req *connect.Request[taskv1.UpdateTaskRequest],
) (*connect.Response[taskv1.UpdateTaskResponse], error) {
	scope, actor, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.UpdateTaskResponse
	var pending []PendingBoardEvent
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, pending, err = s.UpdateTaskTx(ctx, tx, actor, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	s.PublishEvents(ctx, *scope.WorkspaceID, pending)
	s.notifyTaskChanged(ctx, resp.GetTask().GetId(), TaskChangeTriggerUpdated)
	return connect.NewResponse(resp), nil
}

// UpdateTaskTx updates a task inside an existing scoped transaction.
func (s *BoardService) UpdateTaskTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	msg *taskv1.UpdateTaskRequest,
) (*taskv1.UpdateTaskResponse, []PendingBoardEvent, error) {
	taskID, err := uuid.Parse(strings.TrimSpace(msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if idemKey != "" {
		cached := &taskv1.UpdateTaskResponse{}
		replayed, err := s.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "board.update_task", msg, cached)
		if err != nil {
			return nil, nil, err
		}
		if replayed {
			return cached, nil, nil
		}
	}

	cur, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, connect.NewError(connect.CodeNotFound, ErrTaskNotFound)
		}
		return nil, nil, err
	}

	title := cur.Title
	if msg.Title != nil {
		trimmed := strings.TrimSpace(*msg.Title)
		if trimmed == "" || len(trimmed) > defaultMaxTitleLen {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("title must be 1..%d characters", defaultMaxTitleLen))
		}
		title, _ = protocol.DefaultRedactor.RedactText(trimmed)
	}

	desc := cur.Description
	if msg.Description != nil {
		if *msg.Description == "" {
			desc = nil
		} else {
			d, _ := protocol.DefaultRedactor.RedactText(*msg.Description)
			desc = &d
		}
	}

	priority := cur.Priority
	if msg.Priority != nil && *msg.Priority != taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED {
		priority, err = taskPriorityFromProto(*msg.Priority)
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	assigneeChanged := false
	assigneeID := cur.AssigneeAgentID
	if msg.AssigneeAgentId != nil {
		parsed, err := parseOptionalUUID(*msg.AssigneeAgentId, "assignee_agent_id")
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		assigneeChanged = !uuidPtrEqual(assigneeID, parsed)
		assigneeID = parsed
	}

	worktreeID := cur.WorktreeID
	if msg.WorktreeId != nil {
		parsed, err := parseOptionalUUID(*msg.WorktreeId, "worktree_id")
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		worktreeID = parsed
	}

	preferredDevID := cur.PreferredDeviceID
	if msg.PreferredDeviceId != nil {
		parsed, err := parseOptionalUUID(*msg.PreferredDeviceId, "preferred_device_id")
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		preferredDevID = parsed
	}

	dueAt := cur.DueAt
	if msg.DueAt != nil {
		t := msg.DueAt.AsTime().UTC()
		dueAt = &t
	}

	metaBytes := cur.Metadata
	if msg.MetadataJson != nil {
		metaBytes, err = normalizeAndRedactJSON(*msg.MetadataJson, "metadata_json")
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	reviewNote := cur.ReviewNote
	if msg.ReviewNote != nil {
		if *msg.ReviewNote == "" {
			reviewNote = nil
		} else {
			rn, _ := protocol.DefaultRedactor.RedactText(*msg.ReviewNote)
			reviewNote = &rn
		}
	}

	row := tx.QueryRow(ctx, `
		UPDATE tasks
		SET title               = $3,
			description         = $4,
			priority            = $5,
			assignee_agent_id   = $6,
			worktree_id         = $7,
			preferred_device_id = $8,
			due_at              = $9,
			metadata            = $10,
			review_note         = $11
		WHERE id = $1 AND workspace_id = $2
		RETURNING
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, active_session_id, parent_task_id, preferred_device_id,
			review_note, auto_retry_count, last_auto_failed_at, due_at, metadata,
			archived_at, created_at, updated_at`,
		taskID, workspaceID, title, desc, priority, assigneeID, worktreeID, preferredDevID, dueAt, metaBytes, reviewNote,
	)
	pbTask, _, err := scanTaskRow(row)
	if err != nil {
		return nil, nil, err
	}
	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, []*taskv1.Task{pbTask}, []uuid.UUID{taskID}); err != nil {
		return nil, nil, err
	}

	evType := taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED
	if assigneeChanged && msg.Title == nil && msg.Description == nil && msg.Priority == nil {
		evType = taskv1.TaskEventType_TASK_EVENT_TYPE_ASSIGNED
	}
	evPayload, _ := json.Marshal(map[string]any{
		"assignee_agent_id": uuidPtrToString(assigneeID),
	})
	evtProto, evtCursor, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor, evType, nil, nil, evPayload)
	if err != nil {
		return nil, nil, err
	}

	resp := &taskv1.UpdateTaskResponse{Task: pbTask}
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}

	pending := []PendingBoardEvent{
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
					TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pbTask},
				},
			},
		},
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
					TaskEvent: &taskv1.TaskEventAdded{Event: evtProto},
				},
			},
		},
	}
	return resp, pending, nil
}

// MoveTask moves a task card across columns or reorders it within a column,
// locking columns in ascending UUID order, checking WIP limits, handling NUMERIC(20,10)
// midpoint collisions via in-tx column rebalance, and triggering auto_start_on_ready
// exclusively for human moves.
func (s *BoardService) MoveTask(
	ctx context.Context,
	req *connect.Request[taskv1.MoveTaskRequest],
) (*connect.Response[taskv1.MoveTaskResponse], error) {
	scope, actor, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.MoveTaskResponse
	var pending []PendingBoardEvent
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, pending, err = s.MoveTaskTx(ctx, tx, actor, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	s.PublishEvents(ctx, *scope.WorkspaceID, pending)
	return connect.NewResponse(resp), nil
}

// MoveTaskTx executes MoveTask inside an existing scoped transaction.
func (s *BoardService) MoveTaskTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	msg *taskv1.MoveTaskRequest,
) (*taskv1.MoveTaskResponse, []PendingBoardEvent, error) {
	taskID, err := uuid.Parse(strings.TrimSpace(msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}
	targetColID, err := uuid.Parse(strings.TrimSpace(msg.GetTargetColumnId()))
	if err != nil || targetColID == uuid.Nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid target_column_id"))
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if idemKey != "" {
		cached := &taskv1.MoveTaskResponse{}
		replayed, err := s.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "board.move_task", msg, cached)
		if err != nil {
			return nil, nil, err
		}
		if replayed {
			return cached, nil, nil
		}
	}

	cur, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, connect.NewError(connect.CodeNotFound, ErrTaskNotFound)
		}
		return nil, nil, err
	}
	if cur.ArchivedAt != nil {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot move an archived task"))
	}

	resp, pending, err := s.moveTaskCoreTx(ctx, tx, actor, workspaceID, cur, targetColID, msg.GetPosition(), msg.GetWipOverrideConfirmed(), true)
	if err != nil {
		return nil, nil, err
	}
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}
	return resp, pending, nil
}

func (s *BoardService) moveTaskCoreTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	cur taskRow,
	targetColID uuid.UUID,
	rawPosition string,
	wipOverrideConfirmed bool,
	allowAutoStart bool,
) (*taskv1.MoveTaskResponse, []PendingBoardEvent, error) {
	sourceColID := cur.ColumnID

	// Lock involved columns in ascending column_id order to prevent deadlocks & WIP phantom reads.
	lockedCols, err := lockColumnsTx(ctx, tx, cur.BoardID, sourceColID, targetColID)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := lockedCols[sourceColID]; !ok {
		return nil, nil, connect.NewError(connect.CodeNotFound, ErrColumnNotFound)
	}
	targetCol, ok := lockedCols[targetColID]
	if !ok {
		return nil, nil, connect.NewError(connect.CodeNotFound, ErrColumnNotFound)
	}

	automation, err := getBoardAutomationTx(ctx, tx, cur.BoardID)
	if err != nil {
		return nil, nil, err
	}

	// WIP enforcement when moving into a different column with wip_limit.
	wipOverridden := false
	var wipCountBefore int64
	if sourceColID != targetColID && targetCol.WIPLimit != nil {
		if err := tx.QueryRow(ctx, `
			SELECT count(*)::bigint
			FROM tasks
			WHERE column_id = $1 AND archived_at IS NULL`,
			targetColID,
		).Scan(&wipCountBefore); err != nil {
			return nil, nil, err
		}
		if wipCountBefore >= int64(*targetCol.WIPLimit) {
			if actor.ActorType == taskv1.ActorType_ACTOR_TYPE_USER {
				if !wipOverrideConfirmed {
					return nil, nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%w: column %q limit %d reached", ErrWIPLimitExceeded, targetCol.Name, *targetCol.WIPLimit))
				}
			}
			// Human with wip_override_confirmed OR system/agent Soft WIP.
			wipOverridden = true
		}
	}

	// Lock non-archived tasks in target column ordered by (position ASC, id ASC).
	existing, err := listColumnTaskPositionsForUpdateTx(ctx, tx, targetColID)
	if err != nil {
		return nil, nil, err
	}

	others := make([]columnTaskPos, 0, len(existing))
	for _, item := range existing {
		if item.TaskID != cur.ID {
			others = append(others, item)
		}
	}

	newPos, rebalancedUpdates, rebalanced, err := computeMovePosition(others, rawPosition)
	if err != nil {
		return nil, nil, err
	}

	for _, upd := range rebalancedUpdates {
		if _, err := tx.Exec(ctx,
			`UPDATE tasks SET position = $3 WHERE id = $1 AND workspace_id = $2`,
			upd.TaskID, workspaceID, upd.Position.ToPGNumeric(),
		); err != nil {
			return nil, nil, err
		}
	}

	row := tx.QueryRow(ctx, `
		UPDATE tasks
		SET column_id = $3,
			position  = $4
		WHERE id = $1 AND workspace_id = $2
		RETURNING
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, active_session_id, parent_task_id, preferred_device_id,
			review_note, auto_retry_count, last_auto_failed_at, due_at, metadata,
			archived_at, created_at, updated_at`,
		cur.ID, workspaceID, targetColID, newPos.ToPGNumeric(),
	)
	pbTask, _, err := scanTaskRow(row)
	if err != nil {
		return nil, nil, err
	}
	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, []*taskv1.Task{pbTask}, []uuid.UUID{cur.ID}); err != nil {
		return nil, nil, err
	}

	var pending []PendingBoardEvent
	movePayload, _ := json.Marshal(map[string]any{
		"position":   newPos.String(),
		"rebalanced": rebalanced,
	})
	moveEvt, moveCursor, err := insertTaskEventTx(ctx, tx, workspaceID, cur.ID, actor, taskv1.TaskEventType_TASK_EVENT_TYPE_MOVED, &sourceColID, &targetColID, movePayload)
	if err != nil {
		return nil, nil, err
	}
	pending = append(pending,
		PendingBoardEvent{
			Kind:   protocol.SSEKindDelta,
			Cursor: moveCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     moveCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   moveEvt.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskMoved{
					TaskMoved: &taskv1.TaskMovedEvent{
						TaskId:       cur.ID.String(),
						FromColumnId: sourceColID.String(),
						ToColumnId:   targetColID.String(),
						Position:     newPos.String(),
					},
				},
			},
		},
		PendingBoardEvent{
			Kind:   protocol.SSEKindDelta,
			Cursor: moveCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     moveCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   moveEvt.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
					TaskEvent: &taskv1.TaskEventAdded{Event: moveEvt},
				},
			},
		},
	)

	if wipOverridden {
		wipPayload, _ := json.Marshal(map[string]any{
			"wip_limit":         *targetCol.WIPLimit,
			"count_before_move": wipCountBefore,
			"soft_wip":          actor.ActorType != taskv1.ActorType_ACTOR_TYPE_USER,
			"confirmed":         wipOverrideConfirmed,
		})
		wipEvt, wipCursor, err := insertTaskEventTx(ctx, tx, workspaceID, cur.ID, actor, taskv1.TaskEventType_TASK_EVENT_TYPE_WIP_OVERRIDE, &sourceColID, &targetColID, wipPayload)
		if err != nil {
			return nil, nil, err
		}
		pending = append(pending, PendingBoardEvent{
			Kind:   protocol.SSEKindDelta,
			Cursor: wipCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     wipCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   wipEvt.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
					TaskEvent: &taskv1.TaskEventAdded{Event: wipEvt},
				},
			},
		})
	}

	resp := &taskv1.MoveTaskResponse{
		Task:       pbTask,
		Rebalanced: rebalanced,
	}

	// auto_start_on_ready triggers ONLY on human moves into a 'ready' column.
	if allowAutoStart &&
		actor.ActorType == taskv1.ActorType_ACTOR_TYPE_USER &&
		sourceColID != targetColID &&
		targetCol.Category == "ready" &&
		automation.AutoStartOnReady &&
		cur.ActiveSessionID == nil {
		startResp, startEvents, err := s.StartTaskSessionTx(ctx, tx, actor, workspaceID, &taskv1.StartTaskSessionRequest{
			WorkspaceId: workspaceID.String(),
			TaskId:      cur.ID.String(),
		})
		if err != nil {
			return nil, nil, err
		}
		resp.AutoStarted = true
		resp.StartedSessionId = startResp.GetSessionId()
		resp.Task = startResp.GetTask()
		pending = append(pending, startEvents...)
		return resp, pending, nil
	}

	pending = append(pending, PendingBoardEvent{
		Kind:   protocol.SSEKindDelta,
		Cursor: moveCursor,
		Response: &taskv1.SubscribeBoardEventsResponse{
			EventId:     moveCursor.Encode(),
			WorkspaceId: workspaceID.String(),
			Timestamp:   moveEvt.CreatedAt,
			Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
				TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pbTask},
			},
		},
	})
	return resp, pending, nil
}

// ArchiveTask archives or unarchives a task card.
func (s *BoardService) ArchiveTask(
	ctx context.Context,
	req *connect.Request[taskv1.ArchiveTaskRequest],
) (*connect.Response[taskv1.ArchiveTaskResponse], error) {
	scope, actor, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.ArchiveTaskResponse
	var pending []PendingBoardEvent
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, pending, err = s.ArchiveTaskTx(ctx, tx, actor, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	s.PublishEvents(ctx, *scope.WorkspaceID, pending)
	return connect.NewResponse(resp), nil
}

// ArchiveTaskTx archives or unarchives a task inside an existing scoped transaction.
func (s *BoardService) ArchiveTaskTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	msg *taskv1.ArchiveTaskRequest,
) (*taskv1.ArchiveTaskResponse, []PendingBoardEvent, error) {
	taskID, err := uuid.Parse(strings.TrimSpace(msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if idemKey != "" {
		cached := &taskv1.ArchiveTaskResponse{}
		replayed, err := s.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "board.archive_task", msg, cached)
		if err != nil {
			return nil, nil, err
		}
		if replayed {
			return cached, nil, nil
		}
	}

	cur, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, connect.NewError(connect.CodeNotFound, ErrTaskNotFound)
		}
		return nil, nil, err
	}

	if !msg.GetUnarchive() && cur.ActiveSessionID != nil {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot archive task with an active session"))
	}

	var archivedAt *time.Time
	evType := taskv1.TaskEventType_TASK_EVENT_TYPE_UNARCHIVED
	if !msg.GetUnarchive() {
		now := s.now().UTC()
		archivedAt = &now
		evType = taskv1.TaskEventType_TASK_EVENT_TYPE_ARCHIVED
	}

	row := tx.QueryRow(ctx, `
		UPDATE tasks
		SET archived_at = $3
		WHERE id = $1 AND workspace_id = $2
		RETURNING
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, active_session_id, parent_task_id, preferred_device_id,
			review_note, auto_retry_count, last_auto_failed_at, due_at, metadata,
			archived_at, created_at, updated_at`,
		taskID, workspaceID, archivedAt,
	)
	pbTask, _, err := scanTaskRow(row)
	if err != nil {
		return nil, nil, err
	}
	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, []*taskv1.Task{pbTask}, []uuid.UUID{taskID}); err != nil {
		return nil, nil, err
	}

	evtProto, evtCursor, err := insertTaskEventTx(ctx, tx, workspaceID, taskID, actor, evType, nil, nil, []byte("{}"))
	if err != nil {
		return nil, nil, err
	}

	resp := &taskv1.ArchiveTaskResponse{Task: pbTask}
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}

	pending := []PendingBoardEvent{
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
					TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pbTask},
				},
			},
		},
		{
			Kind:   protocol.SSEKindDelta,
			Cursor: evtCursor,
			Response: &taskv1.SubscribeBoardEventsResponse{
				EventId:     evtCursor.Encode(),
				WorkspaceId: workspaceID.String(),
				Timestamp:   evtProto.CreatedAt,
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
					TaskEvent: &taskv1.TaskEventAdded{Event: evtProto},
				},
			},
		},
	}
	return resp, pending, nil
}

// StartTaskSession creates an execution session for a task and atomically claims the task
// via PostgreSQL session_execution_claim.
func (s *BoardService) StartTaskSession(
	ctx context.Context,
	req *connect.Request[taskv1.StartTaskSessionRequest],
) (*connect.Response[taskv1.StartTaskSessionResponse], error) {
	scope, actor, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var resp *taskv1.StartTaskSessionResponse
	var pending []PendingBoardEvent
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		resp, pending, err = s.StartTaskSessionTx(ctx, tx, actor, *scope.WorkspaceID, req.Msg)
		return err
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}
	s.PublishEvents(ctx, *scope.WorkspaceID, pending)
	return connect.NewResponse(resp), nil
}

// StartTaskSessionTx creates a session and calls session_execution_claim inside tx.
func (s *BoardService) StartTaskSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	actor BoardActor,
	workspaceID uuid.UUID,
	msg *taskv1.StartTaskSessionRequest,
) (*taskv1.StartTaskSessionResponse, []PendingBoardEvent, error) {
	taskID, err := uuid.Parse(strings.TrimSpace(msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}

	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if idemKey != "" {
		cached := &taskv1.StartTaskSessionResponse{}
		replayed, err := s.acquireIdempotencyTx(ctx, tx, workspaceID, idemKey, "board.start_task_session", msg, cached)
		if err != nil {
			return nil, nil, err
		}
		if replayed {
			return cached, nil, nil
		}
	}

	// Lock the workspace first so every concurrent start takes locks in the same
	// order (workspace -> task -> session). The count check itself runs just
	// before the session insert; queued starts return before then.
	if err := lockWorkspaceForSessionStartTx(ctx, tx, workspaceID); err != nil {
		return nil, nil, err
	}

	cur, err := getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, connect.NewError(connect.CodeNotFound, ErrTaskNotFound)
		}
		return nil, nil, err
	}
	if cur.ArchivedAt != nil {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot start session on archived task"))
	}
	if cur.ActiveSessionID != nil {
		return nil, nil, connect.NewError(connect.CodeAlreadyExists, errors.New("task already has an active session"))
	}

	// Dependency gate: the task row is already locked FOR UPDATE, so no edge can
	// be added between this check and the session claim below.
	var pending []PendingBoardEvent
	var startOverride *StartOverride
	if s.deps != nil {
		elig, err := s.deps.CheckStartEligibilityTx(ctx, tx, workspaceID, taskID)
		if err != nil {
			return nil, nil, mapTaskGraphError(err)
		}
		if !elig.Allowed {
			if !msg.GetDependencyOverrideConfirmed() {
				return nil, nil, connect.NewError(connect.CodeFailedPrecondition, startBlockedError(elig.UnfinishedDependencies))
			}
			if msg.GetDependencyOverrideToken() == "" ||
				subtle.ConstantTimeCompare([]byte(msg.GetDependencyOverrideToken()), []byte(elig.OverrideToken)) != 1 {
				return nil, nil, connect.NewError(connect.CodeFailedPrecondition, ErrStartOverrideTokenMismatch)
			}
			override, overrideEvents, err := s.deps.RecordStartOverrideTx(
				ctx, tx, workspaceID, taskID,
				msg.GetDependencyOverrideToken(), msg.GetDependencyOverrideNote(), actor,
			)
			if err != nil {
				return nil, nil, mapTaskGraphError(err)
			}
			startOverride = &override
			pending = append(pending, overrideEvents...)
		}
	}

	agentID, err := parseOptionalUUID(msg.GetAgentId(), "agent_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if agentID == nil {
		agentID = cur.AssigneeAgentID
	}

	reqWorktreeID, err := parseOptionalUUID(msg.GetWorktreeId(), "worktree_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	reqPreferredDevID, err := parseOptionalUUID(msg.GetPreferredDeviceId(), "preferred_device_id")
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Offline device routing (#22): when the resolved target device is offline,
	// persist a queued session instead of claiming execution. An online device
	// falls through to the existing active-session path unchanged.
	var routedDeviceID *uuid.UUID
	if s.deps != nil {
		startReq := StartRequest{
			TaskID:            taskID,
			AgentID:           agentID,
			WorktreeID:        reqWorktreeID,
			PreferredDeviceID: reqPreferredDevID,
			Override:          startOverride,
		}
		if rawBudget := strings.TrimSpace(msg.GetMaxBudgetUsd()); rawBudget != "" {
			startReq.MaxBudgetUSD = &rawBudget
		}
		route, routeEvents, err := s.deps.PrepareTaskStartTx(ctx, tx, workspaceID, startReq, actor)
		if err != nil {
			return nil, nil, mapStartRouteError(err)
		}
		pending = append(pending, routeEvents...)
		routedDeviceID = route.DeviceID
		if route.Queued {
			if route.SessionID == nil {
				return nil, nil, connect.NewError(connect.CodeInternal, errors.New("queued route missing session id"))
			}
			pbTask, err := taskRowToProto(ctx, tx, workspaceID, cur)
			if err != nil {
				return nil, nil, err
			}
			resp := buildQueuedSessionResponse(*route.SessionID, route.Reason, pbTask)
			if idemKey != "" {
				if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
					return nil, nil, err
				}
			}
			return resp, pending, nil
		}
	}

	var defaultBudget pgtype.Numeric
	var resolvedAgentID uuid.UUID
	if agentID != nil {
		err := tx.QueryRow(ctx, `
			SELECT id, default_budget_usd
			FROM agents
			WHERE id = $1 AND (workspace_id IS NULL OR workspace_id = $2)`,
			*agentID, workspaceID,
		).Scan(&resolvedAgentID, &defaultBudget)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, connect.NewError(connect.CodeNotFound, errors.New("agent not found in workspace"))
			}
			return nil, nil, err
		}
	} else {
		err := tx.QueryRow(ctx, `
			SELECT id, default_budget_usd
			FROM agents
			WHERE workspace_id = $1 OR workspace_id IS NULL
			ORDER BY (workspace_id = $1) DESC NULLS LAST, is_default DESC, created_at ASC, id ASC
			LIMIT 1`,
			workspaceID,
		).Scan(&resolvedAgentID, &defaultBudget)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no agent available for task session"))
			}
			return nil, nil, err
		}
	}

	worktreeID := reqWorktreeID
	if worktreeID == nil {
		worktreeID = cur.WorktreeID
	}

	preferredDevID := reqPreferredDevID
	if preferredDevID == nil {
		preferredDevID = cur.PreferredDeviceID
	}
	// Always persist the routed worker device. The caller may be a read-only web
	// actor whose device cannot execute the session; falling back to
	// actor.DeviceID would fail later with session_device_mismatch on the node.
	if routedDeviceID != nil {
		preferredDevID = routedDeviceID
	}
	if preferredDevID == nil {
		preferredDevID = actor.DeviceID
	}

	var budgetNumeric pgtype.Numeric
	if rawBudget := strings.TrimSpace(msg.GetMaxBudgetUsd()); rawBudget != "" {
		amt, err := protocol.ParseUSD(rawBudget)
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid max_budget_usd: %w", err))
		}
		if amt <= 0 {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("max_budget_usd must be positive"))
		}
		budgetNumeric = amt.ToPGNumeric()
	} else {
		budgetNumeric = defaultBudget
	}

	// Enforce the workspace concurrency ceiling inside the creation transaction.
	// Locking the workspace row serializes concurrent starts so two racing
	// requests at the limit cannot both observe a stale count.
	if err := enforceWorkspaceSessionLimitTx(ctx, tx, workspaceID); err != nil {
		return nil, nil, err
	}

	sessionID := newUUIDv7()
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (
			id, workspace_id, worktree_id, agent_id, device_id,
			title, max_budget_usd, status, created_by_user_id, session_depth, call_chain
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, 'active', $8, 0, '{}'
		)`,
		sessionID, workspaceID, worktreeID, resolvedAgentID, preferredDevID,
		cur.Title, budgetNumeric, actor.UserID,
	); err != nil {
		return nil, nil, err
	}

	var claimed bool
	var claimedTaskID *uuid.UUID
	var deadlineAt *time.Time
	var claimReason string
	if err := tx.QueryRow(ctx, `
		SELECT claimed, task_id, execution_deadline_at, reason
		FROM session_execution_claim($1::uuid, $2::uuid, $3::uuid, $4::integer)`,
		taskID, sessionID, preferredDevID, defaultSessionTimeoutSeconds,
	).Scan(&claimed, &claimedTaskID, &deadlineAt, &claimReason); err != nil {
		return nil, nil, err
	}
	if !claimed {
		switch claimReason {
		case "task_busy":
			return nil, nil, connect.NewError(connect.CodeAlreadyExists, errors.New("task already has an active session"))
		case "task_archived":
			return nil, nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("task is archived"))
		default:
			return nil, nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session_execution_claim rejected: %s", claimReason))
		}
	}

	// Re-read task after claim (tasks.active_session_id is now populated).
	cur, err = getTaskForUpdateTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return nil, nil, err
	}

	automation, err := getBoardAutomationTx(ctx, tx, cur.BoardID)
	if err != nil {
		return nil, nil, err
	}
	if automation.shouldAutoMoveOnSessionStart() {
		var activeColID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM task_columns
			WHERE board_id = $1 AND category = 'active'
			ORDER BY position ASC, id ASC
			LIMIT 1`,
			cur.BoardID,
		).Scan(&activeColID)
		if err == nil && activeColID != cur.ColumnID {
			moveResp, moveEvents, err := s.moveTaskCoreTx(ctx, tx, SystemActor(), workspaceID, cur, activeColID, "", false, false)
			if err != nil {
				return nil, nil, err
			}
			pending = append(pending, moveEvents...)
			pbTask := moveResp.GetTask()
			resp := buildStartSessionResponse(sessionID, "active", pbTask, deadlineAt)
			if idemKey != "" {
				if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
					return nil, nil, err
				}
			}
			return resp, pending, nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}

	pbTask, err := taskRowToProto(ctx, tx, workspaceID, cur)
	if err != nil {
		return nil, nil, err
	}

	nowTS := timestamppb.New(s.now().UTC())
	curCursor := protocol.Cursor{Seq: s.now().UTC().UnixMicro(), ID: sessionID.String()}
	pending = append(pending, PendingBoardEvent{
		Kind:   protocol.SSEKindDelta,
		Cursor: curCursor,
		Response: &taskv1.SubscribeBoardEventsResponse{
			EventId:     curCursor.Encode(),
			WorkspaceId: workspaceID.String(),
			Timestamp:   nowTS,
			Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
				TaskUpserted: &taskv1.TaskUpsertedEvent{Task: pbTask},
			},
		},
	})

	resp := buildStartSessionResponse(sessionID, "active", pbTask, deadlineAt)
	if idemKey != "" {
		if err := s.completeIdempotencyTx(ctx, tx, workspaceID, idemKey, resp); err != nil {
			return nil, nil, err
		}
	}
	return resp, pending, nil
}

// lockWorkspaceForSessionStartTx takes the workspace row lock that serializes
// concurrent session creation. It also establishes the canonical lock order for
// StartTaskSessionTx (workspace before task) to avoid deadlocks.
func lockWorkspaceForSessionStartTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE`, workspaceID).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeNotFound, errors.New("workspace not found"))
		}
		return err
	}
	return nil
}

// enforceWorkspaceSessionLimitTx locks the workspace row and rejects session
// creation once the configured max_concurrent_sessions ceiling is reached.
// Queued sessions are excluded: they are not executing yet and get their own
// check when dispatched. `waiting_input` sessions are excluded too: they are
// idle between turns and hold no lease, so they must not consume the ceiling.
func enforceWorkspaceSessionLimitTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
	var limit int32
	if err := tx.QueryRow(ctx, `
		SELECT max_concurrent_sessions
		FROM workspaces
		WHERE id = $1
		FOR UPDATE`, workspaceID).Scan(&limit); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeNotFound, errors.New("workspace not found"))
		}
		return err
	}
	var active int32
	if err := tx.QueryRow(ctx, `
		SELECT count(*)::int
		FROM sessions
		WHERE workspace_id = $1
		  AND status IN ('active', 'waiting_approval', 'paused')`, workspaceID).Scan(&active); err != nil {
		return err
	}
	if active >= limit {
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("workspace concurrency limit reached (max_concurrent_sessions=%d)", limit))
	}
	return nil
}

// SessionFinishResult describes the outcome of FinishTaskSessionTx.
type SessionFinishResult struct {
	Transitioned    bool
	PreviousStatus  string
	Status          string
	AlreadyTerminal bool
	TaskReleased    bool
	LeaseReleased   bool
	RolledBack      bool
	AutoMovedToCol  *uuid.UUID
	AutoRetryCount  int16
	TerminalAt      *time.Time
	Reason          string
}

// FinishTaskSession invokes session_execution_finish inside a scoped/system tx and applies
// completion column promotion or bounded failure rollback (incrementing auto_retry_count within
// max_auto_retries and cooldown without re-triggering auto_start_on_ready).
func (s *BoardService) FinishTaskSession(
	ctx context.Context,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	terminalStatus string,
	terminalReason string,
	actorDeviceID *uuid.UUID,
	expectedFencingToken *int64,
) (SessionFinishResult, error) {
	var res SessionFinishResult
	var pending []PendingBoardEvent
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, pending, err = s.FinishTaskSessionTx(ctx, tx, workspaceID, sessionID, terminalStatus, terminalReason, actorDeviceID, expectedFencingToken)
		return err
	})
	if txErr != nil {
		return SessionFinishResult{}, txErr
	}
	s.PublishEvents(ctx, workspaceID, pending)
	return res, nil
}

// FinishTaskSessionTx runs session_execution_finish and board post-terminal automation inside tx.
func (s *BoardService) FinishTaskSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	terminalStatus string,
	terminalReason string,
	actorDeviceID *uuid.UUID,
	expectedFencingToken *int64,
) (SessionFinishResult, []PendingBoardEvent, error) {
	var (
		transitioned    bool
		prevStatus      string
		status          string
		alreadyTerminal bool
		leaseReleased   bool
		taskReleased    bool
		terminalAt      *time.Time
		reason          string
	)
	var reasonPtr *string
	if strings.TrimSpace(terminalReason) != "" {
		r := strings.TrimSpace(terminalReason)
		reasonPtr = &r
	}
	if err := tx.QueryRow(ctx, `
		SELECT transitioned, previous_status, status, already_terminal, lease_released, task_released, terminal_at, reason
		FROM session_execution_finish($1::uuid, $2::varchar, $3::text, $4::uuid, $5::bigint)`,
		sessionID, terminalStatus, reasonPtr, actorDeviceID, expectedFencingToken,
	).Scan(&transitioned, &prevStatus, &status, &alreadyTerminal, &leaseReleased, &taskReleased, &terminalAt, &reason); err != nil {
		return SessionFinishResult{}, nil, err
	}

	res := SessionFinishResult{
		Transitioned:    transitioned,
		PreviousStatus:  prevStatus,
		Status:          status,
		AlreadyTerminal: alreadyTerminal,
		TaskReleased:    taskReleased,
		LeaseReleased:   leaseReleased,
		TerminalAt:      terminalAt,
		Reason:          reason,
	}
	if !transitioned {
		return res, nil, nil
	}

	// A terminal child session must settle its reservation with the parent
	// exactly once: the full reservation is released and the child's actual
	// spend is charged to the parent so no reservation is stranded. The marker
	// insert and the release share this transaction, so a crash either does both
	// or neither.
	if _, err := s.ReleaseChildSessionBudgetTx(ctx, tx, workspaceID, sessionID); err != nil {
		return res, nil, err
	}

	automation, pending, err := s.applyTerminalTaskAutomationTx(ctx, tx, workspaceID, sessionID, status)
	if err != nil {
		return res, nil, err
	}
	res.RolledBack = automation.RolledBack
	res.AutoMovedToCol = automation.MovedTo
	res.AutoRetryCount = automation.AutoRetryCount
	return res, pending, nil
}

// terminalAutomationResult captures the board side effects of a terminal session.
type terminalAutomationResult struct {
	RolledBack     bool
	MovedTo        *uuid.UUID
	AutoRetryCount int16
}

// claimTerminalAutomationTx inserts a durable per-session marker so board
// post-terminal automation and child-budget release are applied exactly once,
// including across reaper retries. The marker is written in the caller's tx.
func claimTerminalAutomationTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, kind string, sessionID uuid.UUID) (bool, error) {
	key := kind + ":" + sessionID.String()
	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (
			workspace_id, idempotency_key, operation, request_hash, status, expires_at
		) VALUES ($1, $2, 'board.terminal_automation', $3, 'completed', clock_timestamp() + interval '30 days')
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, key, sessionID.String(),
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// applyTerminalTaskAutomationTx promotes a completed task to the configured
// completion column or rolls a failed task back with a bounded retry/cooldown.
// The per-session marker makes it idempotent for both the live finish path and
// reaper convergence.
func (s *BoardService) applyTerminalTaskAutomationTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	sessionID uuid.UUID,
	status string,
) (terminalAutomationResult, []PendingBoardEvent, error) {
	var res terminalAutomationResult
	var taskID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT task_id FROM sessions WHERE id = $1 AND workspace_id = $2`, sessionID, workspaceID).Scan(&taskID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return res, nil, nil
		}
		return res, nil, err
	}
	if taskID == nil {
		return res, nil, nil
	}

	claimed, err := claimTerminalAutomationTx(ctx, tx, workspaceID, "board.terminal", sessionID)
	if err != nil {
		return res, nil, err
	}
	if !claimed {
		return res, nil, nil
	}

	cur, err := getTaskForUpdateTx(ctx, tx, workspaceID, *taskID)
	if err != nil {
		return res, nil, err
	}
	res.AutoRetryCount = cur.AutoRetryCount
	if cur.ArchivedAt != nil {
		return res, nil, nil
	}

	automation, err := getBoardAutomationTx(ctx, tx, cur.BoardID)
	if err != nil {
		return res, nil, err
	}

	var pending []PendingBoardEvent
	switch status {
	case "completed":
		if automation.shouldAutoMoveOnSessionComplete() {
			targetColID, found, err := findColumnByCategoryOrNameTx(ctx, tx, cur.BoardID, automation.effectiveCompletionColumn())
			if err != nil {
				return res, nil, err
			}
			if found && targetColID != cur.ColumnID {
				_, moveEvents, err := s.moveTaskCoreTx(ctx, tx, SystemActor(), workspaceID, cur, targetColID, "", false, false)
				if err != nil {
					return res, nil, err
				}
				res.MovedTo = &targetColID
				pending = append(pending, moveEvents...)
			}
		}

	case "failed", "aborted":
		maxRetries := automation.effectiveMaxAutoRetries()
		cooldown := automation.effectiveAutoRetryCooldown()
		now := s.now().UTC()
		withinRetries := int32(cur.AutoRetryCount) < maxRetries
		cooldownElapsed := cur.LastAutoFailedAt == nil || !now.Before(cur.LastAutoFailedAt.Add(cooldown))
		if withinRetries && cooldownElapsed {
			var newCount int16
			var newFailedAt *time.Time
			if err := tx.QueryRow(ctx, `
				UPDATE tasks
				SET auto_retry_count    = auto_retry_count + 1,
					last_auto_failed_at = $3
				WHERE id = $1 AND workspace_id = $2
				RETURNING auto_retry_count, last_auto_failed_at`,
				cur.ID, workspaceID, now,
			).Scan(&newCount, &newFailedAt); err != nil {
				return res, nil, err
			}
			cur.AutoRetryCount = newCount
			cur.LastAutoFailedAt = newFailedAt
			res.AutoRetryCount = newCount

			targetColID, found, err := findColumnByCategoryOrNameTx(ctx, tx, cur.BoardID, automation.effectiveFailureColumn())
			if err != nil {
				return res, nil, err
			}
			if found && targetColID != cur.ColumnID {
				// System rollback: Soft WIP, and allowAutoStart=false so auto_start_on_ready NEVER triggers.
				_, moveEvents, err := s.moveTaskCoreTx(ctx, tx, SystemActor(), workspaceID, cur, targetColID, "", false, false)
				if err != nil {
					return res, nil, err
				}
				res.RolledBack = true
				res.MovedTo = &targetColID
				pending = append(pending, moveEvents...)
			}
		}
	}

	return res, pending, nil
}

// ReleaseChildSessionBudgetTx returns a child session's reservation to its
// parent exactly once: the full reserved amount is released and the child's
// actual spend is charged to the parent. The marker is written before the
// release in the same transaction; callers must pass the scoped/system tx that
// is transitioning the child.
func (s *BoardService) ReleaseChildSessionBudgetTx(ctx context.Context, tx pgx.Tx, workspaceID, sessionID uuid.UUID) (bool, error) {
	var (
		parentID  *uuid.UUID
		maxBudget pgtype.Numeric
		spent     pgtype.Numeric
	)
	if err := tx.QueryRow(ctx, `
		SELECT parent_session_id, max_budget_usd, spent_usd
		FROM sessions
		WHERE id = $1 AND workspace_id = $2`,
		sessionID, workspaceID,
	).Scan(&parentID, &maxBudget, &spent); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if parentID == nil {
		return false, nil
	}

	claimed, err := claimTerminalAutomationTx(ctx, tx, workspaceID, "board.child_budget", sessionID)
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}

	maxAmt, err := protocol.FromPGNumeric(maxBudget)
	if err != nil {
		return true, err
	}
	spentAmt, err := protocol.FromPGNumeric(spent)
	if err != nil {
		return true, err
	}
	if maxAmt <= 0 {
		return true, nil
	}
	// Release the whole reservation held on the parent and charge the child's
	// actual spend, so the parent does not keep an idle reservation forever.
	if _, err := tx.Exec(ctx, `SELECT * FROM session_budget_release($1::uuid, $2::numeric, $3::numeric)`,
		*parentID, maxAmt.ToPGNumeric(), spentAmt.ToPGNumeric()); err != nil {
		return true, err
	}
	return true, nil
}

// ConvergeTerminalSessions applies board auto-transition/retry-cooldown and
// child-budget release for sessions whose terminal transition was performed by
// the reaper's SQL convergence instead of the live finish RPC. Both side effects
// are marker-guarded, so repeated passes are no-ops.
func (s *BoardService) ConvergeTerminalSessions(ctx context.Context, limit int32) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	type terminalSession struct {
		id          uuid.UUID
		workspaceID uuid.UUID
		status      string
	}
	var byWorkspace = make(map[uuid.UUID][]PendingBoardEvent)
	processed := 0
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.workspace_id, s.status
			FROM sessions s
			WHERE s.status IN ('completed', 'failed', 'aborted')
			  AND s.terminal_at >= clock_timestamp() - interval '1 hour'
			  AND (
			      (s.task_id IS NOT NULL AND NOT EXISTS (
			          SELECT 1 FROM hub_idempotency_keys k
			          WHERE k.workspace_id = s.workspace_id
			            AND k.idempotency_key = 'board.terminal:' || s.id::text))
			      OR
			      (s.parent_session_id IS NOT NULL AND NOT EXISTS (
			          SELECT 1 FROM hub_idempotency_keys k
			          WHERE k.workspace_id = s.workspace_id
			            AND k.idempotency_key = 'board.child_budget:' || s.id::text))
			  )
			ORDER BY s.terminal_at ASC, s.id ASC
			LIMIT $1`,
			limit,
		)
		if err != nil {
			return err
		}
		var found []terminalSession
		for rows.Next() {
			var rec terminalSession
			if err := rows.Scan(&rec.id, &rec.workspaceID, &rec.status); err != nil {
				rows.Close()
				return err
			}
			found = append(found, rec)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		for _, rec := range found {
			if _, err := s.ReleaseChildSessionBudgetTx(ctx, tx, rec.workspaceID, rec.id); err != nil {
				return err
			}
			_, events, err := s.applyTerminalTaskAutomationTx(ctx, tx, rec.workspaceID, rec.id, rec.status)
			if err != nil {
				return err
			}
			if len(events) > 0 {
				byWorkspace[rec.workspaceID] = append(byWorkspace[rec.workspaceID], events...)
			}
			processed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for wsID, events := range byWorkspace {
		s.PublishEvents(ctx, wsID, events)
	}
	return processed, nil
}

// ListTaskEvents lists paginated audit events for a task ordered newest-first.
func (s *BoardService) ListTaskEvents(
	ctx context.Context,
	req *connect.Request[taskv1.ListTaskEventsRequest],
) (*connect.Response[taskv1.ListTaskEventsResponse], error) {
	scope, _, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	taskID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetTaskId()))
	if err != nil || taskID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
	}
	pageSize := normalizePageSize(req.Msg.GetPageSize())
	offset, err := decodePageOffset(req.Msg.GetPageToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var events []*taskv1.TaskEvent
	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, task_id, actor_type, actor_agent_id, actor_device_id,
				actor_user_id, event_type, from_column_id, to_column_id, payload, created_at
			FROM task_events
			WHERE workspace_id = $1 AND task_id = $2
			ORDER BY created_at DESC, id DESC
			LIMIT $3 OFFSET $4`,
			*scope.WorkspaceID, taskID, pageSize+1, offset,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			ev, err := scanTaskEventRow(rows)
			if err != nil {
				return err
			}
			events = append(events, ev)
		}
		return rows.Err()
	})
	if txErr != nil {
		return nil, mapBoardError(txErr)
	}

	var nextToken string
	if len(events) > pageSize {
		events = events[:pageSize]
		nextToken = encodePageOffset(offset + pageSize)
	}
	return connect.NewResponse(&taskv1.ListTaskEventsResponse{
		Events:        events,
		NextPageToken: nextToken,
	}), nil
}

// SubscribeBoardEvents streams an initial snapshot (or missed event delta when Last-Event-ID is set)
// followed by live board events from BoardEventPublisher.
func (s *BoardService) SubscribeBoardEvents(
	ctx context.Context,
	req *connect.Request[taskv1.SubscribeBoardEventsRequest],
	stream *connect.ServerStream[taskv1.SubscribeBoardEventsResponse],
) error {
	scope, _, err := s.resolveScopeAndActor(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return err
	}
	wsID := *scope.WorkspaceID
	topic := protocol.WorkspaceBoardTopic(wsID.String())

	// Subscribe before loading snapshot/replay so no events between DB read and stream loop are missed.
	ch, unsub, err := s.publisher.Subscribe(ctx, topic)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("subscribe board events: %w", err))
	}
	defer unsub()

	lastEventID := strings.TrimSpace(req.Msg.GetLastEventId())
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(req.Header().Get("Last-Event-ID"))
	}

	var highWater protocol.Cursor
	if lastEventID == "" {
		snapResp, snapCursor, err := s.loadBoardSnapshot(ctx, scope)
		if err != nil {
			return mapBoardError(err)
		}
		highWater = snapCursor
		if err := stream.Send(snapResp); err != nil {
			return err
		}
	} else {
		cursor, parseErr := protocol.ParseLastEventID(lastEventID)
		if parseErr != nil {
			if err := stream.Send(&taskv1.SubscribeBoardEventsResponse{
				EventId:     lastEventID,
				WorkspaceId: wsID.String(),
				Timestamp:   timestamppb.New(s.now().UTC()),
				Payload: &taskv1.SubscribeBoardEventsResponse_ReconnectHint{
					ReconnectHint: &taskv1.BoardReconnectHint{
						Reason:       "invalid_last_event_id",
						RetryAfterMs: 0,
					},
				},
			}); err != nil {
				return err
			}
			snapResp, snapCursor, err := s.loadBoardSnapshot(ctx, scope)
			if err != nil {
				return mapBoardError(err)
			}
			highWater = snapCursor
			if err := stream.Send(snapResp); err != nil {
				return err
			}
		} else {
			replay, gapExceeded, err := s.loadMissedEvents(ctx, scope, cursor)
			if err != nil {
				return mapBoardError(err)
			}
			if gapExceeded {
				if err := stream.Send(&taskv1.SubscribeBoardEventsResponse{
					EventId:     cursor.Encode(),
					WorkspaceId: wsID.String(),
					Timestamp:   timestamppb.New(s.now().UTC()),
					Payload: &taskv1.SubscribeBoardEventsResponse_ReconnectHint{
						ReconnectHint: &taskv1.BoardReconnectHint{
							Reason:       "cursor_gap_resync",
							RetryAfterMs: 0,
						},
					},
				}); err != nil {
					return err
				}
				snapResp, snapCursor, err := s.loadBoardSnapshot(ctx, scope)
				if err != nil {
					return mapBoardError(err)
				}
				highWater = snapCursor
				if err := stream.Send(snapResp); err != nil {
					return err
				}
			} else {
				highWater = cursor
				for _, item := range replay {
					if item.cursor.Compare(highWater) > 0 {
						highWater = item.cursor
					}
					if err := stream.Send(item.resp); err != nil {
						return err
					}
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case evt, ok := <-ch:
			if !ok {
				return nil
			}
			if !highWater.IsZero() && evt.ID.Compare(highWater) <= 0 && evt.Kind != protocol.SSEKindReconnect {
				continue
			}
			resp, err := sseEventToBoardResponse(evt)
			if err != nil {
				continue
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
			if evt.ID.Compare(highWater) > 0 {
				highWater = evt.ID
			}
		}
	}
}

type replayItem struct {
	cursor protocol.Cursor
	resp   *taskv1.SubscribeBoardEventsResponse
}

func (s *BoardService) loadBoardSnapshot(ctx context.Context, scope db.Scope) (*taskv1.SubscribeBoardEventsResponse, protocol.Cursor, error) {
	var snap *taskv1.BoardSnapshot
	var snapTime time.Time
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		boardResp, err := getBoardTx(ctx, tx, *scope.WorkspaceID)
		if err != nil {
			return err
		}
		tasksResp, err := s.ListTasksTx(ctx, tx, *scope.WorkspaceID, &taskv1.ListTasksRequest{
			WorkspaceId:     scope.WorkspaceID.String(),
			IncludeArchived: false,
			PageSize:        maxPageSize,
		})
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(created_at), now()) FROM task_events WHERE workspace_id = $1`, *scope.WorkspaceID).Scan(&snapTime); err != nil {
			return err
		}
		snap = &taskv1.BoardSnapshot{
			Board:   boardResp.GetBoard(),
			Columns: boardResp.GetColumns(),
			Tasks:   tasksResp.GetTasks(),
			Tags:    boardResp.GetTags(),
		}
		return nil
	})
	if err != nil {
		return nil, protocol.Cursor{}, err
	}
	if snapTime.IsZero() {
		snapTime = s.now().UTC()
	}
	cursor := protocol.Cursor{
		Seq: snapTime.UTC().UnixMicro(),
		ID:  "snapshot",
	}
	return &taskv1.SubscribeBoardEventsResponse{
		EventId:     cursor.Encode(),
		WorkspaceId: scope.WorkspaceID.String(),
		Timestamp:   timestamppb.New(snapTime.UTC()),
		Payload: &taskv1.SubscribeBoardEventsResponse_Snapshot{
			Snapshot: snap,
		},
	}, cursor, nil
}

func (s *BoardService) loadMissedEvents(ctx context.Context, scope db.Scope, cursor protocol.Cursor) ([]replayItem, bool, error) {
	since := time.UnixMicro(cursor.Seq).UTC()
	var items []replayItem
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, task_id, actor_type, actor_agent_id, actor_device_id,
				actor_user_id, event_type, from_column_id, to_column_id, payload, created_at
			FROM task_events
			WHERE workspace_id = $1
			  AND created_at >= $2
			ORDER BY created_at ASC, id ASC
			LIMIT $3`,
			*scope.WorkspaceID, since, maxReplayEvents+2,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			ev, err := scanTaskEventRow(rows)
			if err != nil {
				return err
			}
			evCursor := protocol.Cursor{
				Seq: ev.GetCreatedAt().AsTime().UTC().UnixMicro(),
				ID:  ev.GetId(),
			}
			if evCursor.Compare(cursor) <= 0 {
				continue
			}
			items = append(items, replayItem{
				cursor: evCursor,
				resp: &taskv1.SubscribeBoardEventsResponse{
					EventId:     evCursor.Encode(),
					WorkspaceId: scope.WorkspaceID.String(),
					Timestamp:   ev.GetCreatedAt(),
					Payload: &taskv1.SubscribeBoardEventsResponse_TaskEvent{
						TaskEvent: &taskv1.TaskEventAdded{Event: ev},
					},
				},
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}
	if len(items) > maxReplayEvents {
		return nil, true, nil
	}
	return items, false, nil
}

// PublishEvents emits post-commit PendingBoardEvents through BoardEventPublisher.
func (s *BoardService) PublishEvents(ctx context.Context, workspaceID uuid.UUID, events []PendingBoardEvent) {
	if s.publisher == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		sseEvt, err := pendingBoardEventToSSEEvent(workspaceID, ev)
		if err != nil {
			continue
		}
		_ = s.publisher.Publish(ctx, sseEvt)
	}
}

// notifyTaskChanged invokes the post-commit classification hook. Hooks are
// fail-open: a nil ID or a synchronous panic in a caller-provided hook is
// contained here so it can never fail an already-committed board mutation.
func (s *BoardService) notifyTaskChanged(ctx context.Context, rawTaskID, trigger string) {
	if s.onTaskChanged == nil {
		return
	}
	taskID, err := uuid.Parse(strings.TrimSpace(rawTaskID))
	if err != nil || taskID == uuid.Nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		s.onTaskChanged(ctx, taskID, trigger)
	}()
}

func (s *BoardService) resolveScopeAndActor(ctx context.Context, bodyWorkspaceID string) (db.Scope, BoardActor, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return db.Scope{}, BoardActor{}, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated principal required"))
	}
	wsID, err := resolveRequiredWorkspaceID(scope.WorkspaceID, bodyWorkspaceID)
	if err != nil {
		return db.Scope{}, BoardActor{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	scope.WorkspaceID = &wsID

	actor := BoardActor{
		UserID:   scope.UserID,
		DeviceID: scope.DeviceID,
	}
	if p, ok := s.principalExtractor(ctx); ok {
		if p.IsUser {
			actor.ActorType = taskv1.ActorType_ACTOR_TYPE_USER
			actor.UserID = p.UserID
			actor.DeviceID = p.DeviceID
		} else if p.IsDevice {
			actor.ActorType = taskv1.ActorType_ACTOR_TYPE_AGENT
			actor.DeviceID = p.DeviceID
		}
	}
	if actor.ActorType == taskv1.ActorType_ACTOR_TYPE_UNSPECIFIED {
		if scope.UserID != nil {
			actor.ActorType = taskv1.ActorType_ACTOR_TYPE_USER
		} else if scope.DeviceID != nil {
			actor.ActorType = taskv1.ActorType_ACTOR_TYPE_AGENT
		} else {
			actor.ActorType = taskv1.ActorType_ACTOR_TYPE_SYSTEM
		}
	}
	return scope, actor, nil
}

type columnRow struct {
	ID          uuid.UUID
	BoardID     uuid.UUID
	WorkspaceID uuid.UUID
	Name        string
	Category    string
	Position    Position
	WIPLimit    *int32
	IsDefault   bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type taskRow struct {
	ID                uuid.UUID
	BoardID           uuid.UUID
	WorkspaceID       uuid.UUID
	ColumnID          uuid.UUID
	Title             string
	Description       *string
	Priority          string
	Position          pgtype.Numeric
	AssigneeAgentID   *uuid.UUID
	WorktreeID        *uuid.UUID
	ActiveSessionID   *uuid.UUID
	ParentTaskID      *uuid.UUID
	PreferredDeviceID *uuid.UUID
	ReviewNote        *string
	AutoRetryCount    int16
	LastAutoFailedAt  *time.Time
	DueAt             *time.Time
	Metadata          []byte
	ArchivedAt        *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type columnTaskPos struct {
	TaskID   uuid.UUID
	Position Position
}

type positionUpdate struct {
	TaskID   uuid.UUID
	Position Position
}

func getBoardTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) (*taskv1.GetBoardResponse, error) {
	var (
		boardID, wsID uuid.UUID
		name          string
		description   *string
		automation    []byte
		createdAt     time.Time
		updatedAt     time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT id, workspace_id, name, description, automation, created_at, updated_at
		FROM task_boards
		WHERE workspace_id = $1`,
		workspaceID,
	).Scan(&boardID, &wsID, &name, &description, &automation, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, ErrBoardNotFound)
		}
		return nil, err
	}

	colRows, err := tx.Query(ctx, `
		SELECT id, board_id, workspace_id, name, category, position, wip_limit, is_default, created_at, updated_at
		FROM task_columns
		WHERE board_id = $1
		ORDER BY position ASC, id ASC`,
		boardID,
	)
	if err != nil {
		return nil, err
	}
	defer colRows.Close()

	var cols []*taskv1.TaskColumn
	for colRows.Next() {
		c, err := scanColumnProto(colRows)
		if err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	if err := colRows.Err(); err != nil {
		return nil, err
	}

	tagRows, err := tx.Query(ctx, `
		SELECT id, workspace_id, name, description, color, parent_tag_id, is_archived, metadata, created_at, updated_at
		FROM task_tags
		WHERE workspace_id = $1 AND is_archived = false
		ORDER BY name ASC, id ASC`,
		workspaceID,
	)
	if err != nil {
		return nil, err
	}
	defer tagRows.Close()

	var tags []*taskv1.TaskTag
	for tagRows.Next() {
		var (
			id, twsID   uuid.UUID
			tname, desc string
			color       string
			parentTagID *uuid.UUID
			isArchived  bool
			metaBytes   []byte
			tCreated    time.Time
			tUpdated    time.Time
		)
		if err := tagRows.Scan(&id, &twsID, &tname, &desc, &color, &parentTagID, &isArchived, &metaBytes, &tCreated, &tUpdated); err != nil {
			return nil, err
		}
		tags = append(tags, &taskv1.TaskTag{
			Id:           id.String(),
			WorkspaceId:  twsID.String(),
			Name:         tname,
			Description:  desc,
			Color:        color,
			ParentTagId:  uuidPtrToString(parentTagID),
			IsArchived:   isArchived,
			MetadataJson: string(metaBytes),
			CreatedAt:    timestamppb.New(tCreated),
			UpdatedAt:    timestamppb.New(tUpdated),
		})
	}
	if err := tagRows.Err(); err != nil {
		return nil, err
	}

	return &taskv1.GetBoardResponse{
		Board: &taskv1.TaskBoard{
			Id:             boardID.String(),
			WorkspaceId:    wsID.String(),
			Name:           name,
			Description:    derefString(description),
			AutomationJson: string(automation),
			CreatedAt:      timestamppb.New(createdAt),
			UpdatedAt:      timestamppb.New(updatedAt),
		},
		Columns: cols,
		Tags:    tags,
	}, nil
}

func lockColumnsTx(ctx context.Context, tx pgx.Tx, boardID uuid.UUID, colIDs ...uuid.UUID) (map[uuid.UUID]columnRow, error) {
	sorted := SortColumnIDsForLock(colIDs...)
	if len(sorted) == 0 {
		return map[uuid.UUID]columnRow{}, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, board_id, workspace_id, name, category, position, wip_limit, is_default, created_at, updated_at
		FROM task_columns
		WHERE id = ANY($1::uuid[]) AND board_id = $2
		ORDER BY id ASC
		FOR UPDATE`,
		sorted, boardID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uuid.UUID]columnRow, len(sorted))
	for rows.Next() {
		var c columnRow
		var posNum pgtype.Numeric
		if err := rows.Scan(&c.ID, &c.BoardID, &c.WorkspaceID, &c.Name, &c.Category, &posNum, &c.WIPLimit, &c.IsDefault, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		pos, err := PositionFromPGNumeric(posNum)
		if err != nil {
			return nil, err
		}
		c.Position = pos
		out[c.ID] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func listColumnTaskPositionsForUpdateTx(ctx context.Context, tx pgx.Tx, columnID uuid.UUID) ([]columnTaskPos, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, position
		FROM tasks
		WHERE column_id = $1 AND archived_at IS NULL
		ORDER BY position ASC, id ASC
		FOR UPDATE`,
		columnID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []columnTaskPos
	for rows.Next() {
		var id uuid.UUID
		var posNum pgtype.Numeric
		if err := rows.Scan(&id, &posNum); err != nil {
			return nil, err
		}
		pos, err := PositionFromPGNumeric(posNum)
		if err != nil {
			return nil, err
		}
		out = append(out, columnTaskPos{TaskID: id, Position: pos})
	}
	return out, rows.Err()
}

func computeCreatePosition(existing []columnTaskPos, rawPosition string) (Position, []positionUpdate, bool, error) {
	return computeMovePosition(existing, rawPosition)
}

func computeMovePosition(existing []columnTaskPos, rawPosition string) (Position, []positionUpdate, bool, error) {
	trimmed := strings.TrimSpace(rawPosition)
	if trimmed == "" {
		if len(existing) == 0 {
			p, err := PositionFromSlot(0)
			return p, nil, false, err
		}
		last := existing[len(existing)-1].Position
		if next, ok := last.AddStep(); ok {
			return next, nil, false, nil
		}
		// Overflow: rebalance existing tasks + appended task cleanly.
		rebal, err := RebalancePositions(len(existing) + 1)
		if err != nil {
			return Position{}, nil, false, err
		}
		updates := make([]positionUpdate, len(existing))
		for i, item := range existing {
			updates[i] = positionUpdate{TaskID: item.TaskID, Position: rebal[i]}
		}
		return rebal[len(existing)], updates, true, nil
	}

	reqPos, err := ParsePosition(trimmed)
	if err != nil {
		return Position{}, nil, false, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if reqPos.IsZero() {
		return Position{}, nil, false, connect.NewError(connect.CodeInvalidArgument, errors.New("position must be > 0"))
	}

	collisionIdx := -1
	for i, item := range existing {
		if item.Position.Cmp(reqPos) == 0 {
			collisionIdx = i
			break
		}
	}
	if collisionIdx < 0 {
		return reqPos, nil, false, nil
	}

	// Collision detected: attempt midpoint between collisionIdx and neighbor if possible,
	// else rebalance entire column cleanly to 1000, 2000, ...
	if collisionIdx == 0 {
		if mid, ok := ComputeMidpoint(newPosition(nil), existing[0].Position); ok && !mid.IsZero() {
			return mid, nil, false, nil
		}
	} else {
		if mid, ok := ComputeMidpoint(existing[collisionIdx-1].Position, existing[collisionIdx].Position); ok {
			return mid, nil, false, nil
		}
	}

	rebal, err := RebalancePositions(len(existing) + 1)
	if err != nil {
		return Position{}, nil, false, err
	}
	updates := make([]positionUpdate, 0, len(existing))
	var movedPos Position
	slot := 0
	for i, item := range existing {
		if i == collisionIdx {
			movedPos = rebal[slot]
			slot++
		}
		updates = append(updates, positionUpdate{TaskID: item.TaskID, Position: rebal[slot]})
		slot++
	}
	return movedPos, updates, true, nil
}

// ComputeInsertBetween computes the position between existing[afterIdx] and existing[afterIdx+1]
// (use afterIdx = -1 to insert before existing[0], or afterIdx = len(existing)-1 to append).
// When midpoint precision in NUMERIC(20,10) is exhausted, it returns rebalanced=true with
// canonical 1000, 2000, ... positions for every existing item and the inserted item.
func ComputeInsertBetween(existing []Position, afterIdx int) (inserted Position, rebalancedExisting []Position, rebalanced bool, err error) {
	if afterIdx < -1 || afterIdx >= len(existing) {
		return Position{}, nil, false, fmt.Errorf("%w: afterIdx %d out of range", ErrInvalidPosition, afterIdx)
	}
	if len(existing) == 0 {
		p, err := PositionFromSlot(0)
		return p, nil, false, err
	}
	if afterIdx == len(existing)-1 {
		if next, ok := existing[len(existing)-1].AddStep(); ok {
			return next, nil, false, nil
		}
	} else if afterIdx == -1 {
		if mid, ok := ComputeMidpoint(newPosition(nil), existing[0]); ok && !mid.IsZero() {
			return mid, nil, false, nil
		}
	} else {
		if mid, ok := ComputeMidpoint(existing[afterIdx], existing[afterIdx+1]); ok {
			return mid, nil, false, nil
		}
	}

	all, err := RebalancePositions(len(existing) + 1)
	if err != nil {
		return Position{}, nil, false, err
	}
	rebalancedExisting = make([]Position, 0, len(existing))
	slot := 0
	for i := range existing {
		if i == afterIdx+1 {
			inserted = all[slot]
			slot++
		}
		rebalancedExisting = append(rebalancedExisting, all[slot])
		slot++
	}
	if afterIdx == len(existing)-1 {
		inserted = all[slot]
	}
	return inserted, rebalancedExisting, true, nil
}

func getBoardAutomationTx(ctx context.Context, tx pgx.Tx, boardID uuid.UUID) (BoardAutomationConfig, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT automation FROM task_boards WHERE id = $1`, boardID).Scan(&raw); err != nil {
		return BoardAutomationConfig{}, err
	}
	var cfg BoardAutomationConfig
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return BoardAutomationConfig{}, nil
		}
	}
	return cfg, nil
}

func findColumnByCategoryOrNameTx(ctx context.Context, tx pgx.Tx, boardID uuid.UUID, target string) (uuid.UUID, bool, error) {
	var colID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id
		FROM task_columns
		WHERE board_id = $1
		  AND (category = $2 OR lower(name) = lower($2))
		ORDER BY (category = $2) DESC, position ASC, id ASC
		LIMIT 1`,
		boardID, strings.TrimSpace(target),
	).Scan(&colID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, err
	}
	return colID, true, nil
}

func getTaskForUpdateTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID uuid.UUID) (taskRow, error) {
	var t taskRow
	err := tx.QueryRow(ctx, `
		SELECT
			id, board_id, workspace_id, column_id, title, description, priority, position,
			assignee_agent_id, worktree_id, active_session_id, parent_task_id, preferred_device_id,
			review_note, auto_retry_count, last_auto_failed_at, due_at, metadata,
			archived_at, created_at, updated_at
		FROM tasks
		WHERE id = $1 AND workspace_id = $2
		FOR UPDATE`,
		taskID, workspaceID,
	).Scan(
		&t.ID, &t.BoardID, &t.WorkspaceID, &t.ColumnID, &t.Title, &t.Description, &t.Priority, &t.Position,
		&t.AssigneeAgentID, &t.WorktreeID, &t.ActiveSessionID, &t.ParentTaskID, &t.PreferredDeviceID,
		&t.ReviewNote, &t.AutoRetryCount, &t.LastAutoFailedAt, &t.DueAt, &t.Metadata,
		&t.ArchivedAt, &t.CreatedAt, &t.UpdatedAt,
	)
	return t, err
}

func insertTaskEventTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	taskID uuid.UUID,
	actor BoardActor,
	evType taskv1.TaskEventType,
	fromColID *uuid.UUID,
	toColID *uuid.UUID,
	payload []byte,
) (*taskv1.TaskEvent, protocol.Cursor, error) {
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	redactedPayload, _ := protocol.DefaultRedactor.RedactJSON(payload)
	if !json.Valid(redactedPayload) {
		redactedPayload = []byte("{}")
	}

	evID := newUUIDv7()
	row := tx.QueryRow(ctx, `
		INSERT INTO task_events (
			id, workspace_id, task_id, actor_type, actor_agent_id, actor_device_id,
			actor_user_id, event_type, from_column_id, to_column_id, payload
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
		)
		RETURNING
			id, workspace_id, task_id, actor_type, actor_agent_id, actor_device_id,
			actor_user_id, event_type, from_column_id, to_column_id, payload, created_at`,
		evID, workspaceID, taskID, actorTypeToDB(actor.ActorType),
		actor.AgentID, actor.DeviceID, actor.UserID,
		taskEventTypeToDB(evType), fromColID, toColID, redactedPayload,
	)
	ev, err := scanTaskEventRow(row)
	if err != nil {
		return nil, protocol.Cursor{}, err
	}
	cursor := protocol.Cursor{
		Seq: ev.GetCreatedAt().AsTime().UTC().UnixMicro(),
		ID:  ev.GetId(),
	}
	return ev, cursor, nil
}

func (s *BoardService) acquireIdempotencyTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key string,
	operation string,
	reqMsg proto.Message,
	outResp proto.Message,
) (bool, error) {
	return idempotency.Acquire(ctx, tx, workspaceID, key, operation, reqMsg, outResp, s.now(), defaultBoardIdempotencyTTL)
}

func (s *BoardService) completeIdempotencyTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key string,
	resp proto.Message,
) error {
	return idempotency.Complete(ctx, tx, workspaceID, key, resp)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanColumnProto(row rowScanner) (*taskv1.TaskColumn, error) {
	var (
		id, boardID, wsID uuid.UUID
		name, category    string
		posNum            pgtype.Numeric
		wipLimit          *int32
		isDefault         bool
		created, updated  time.Time
	)
	if err := row.Scan(&id, &boardID, &wsID, &name, &category, &posNum, &wipLimit, &isDefault, &created, &updated); err != nil {
		return nil, err
	}
	pos, err := PositionFromPGNumeric(posNum)
	if err != nil {
		return nil, err
	}
	return &taskv1.TaskColumn{
		Id:          id.String(),
		BoardId:     boardID.String(),
		WorkspaceId: wsID.String(),
		Name:        name,
		Category:    columnCategoryToProto(category),
		Position:    pos.String(),
		WipLimit:    wipLimit,
		IsDefault:   isDefault,
		CreatedAt:   timestamppb.New(created),
		UpdatedAt:   timestamppb.New(updated),
	}, nil
}

func scanTaskRow(row rowScanner) (*taskv1.Task, uuid.UUID, error) {
	var t taskRow
	if err := row.Scan(
		&t.ID, &t.BoardID, &t.WorkspaceID, &t.ColumnID, &t.Title, &t.Description, &t.Priority, &t.Position,
		&t.AssigneeAgentID, &t.WorktreeID, &t.ActiveSessionID, &t.ParentTaskID, &t.PreferredDeviceID,
		&t.ReviewNote, &t.AutoRetryCount, &t.LastAutoFailedAt, &t.DueAt, &t.Metadata,
		&t.ArchivedAt, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return nil, uuid.Nil, err
	}
	pos, err := PositionFromPGNumeric(t.Position)
	if err != nil {
		return nil, uuid.Nil, err
	}
	pb := &taskv1.Task{
		Id:                t.ID.String(),
		BoardId:           t.BoardID.String(),
		WorkspaceId:       t.WorkspaceID.String(),
		ColumnId:          t.ColumnID.String(),
		Title:             t.Title,
		Description:       derefString(t.Description),
		Priority:          taskPriorityToProto(t.Priority),
		Position:          pos.String(),
		AssigneeAgentId:   uuidPtrToString(t.AssigneeAgentID),
		WorktreeId:        uuidPtrToString(t.WorktreeID),
		ActiveSessionId:   uuidPtrToString(t.ActiveSessionID),
		ParentTaskId:      uuidPtrToString(t.ParentTaskID),
		PreferredDeviceId: uuidPtrToString(t.PreferredDeviceID),
		ReviewNote:        derefString(t.ReviewNote),
		AutoRetryCount:    int32(t.AutoRetryCount),
		MetadataJson:      string(t.Metadata),
		CreatedAt:         timestamppb.New(t.CreatedAt),
		UpdatedAt:         timestamppb.New(t.UpdatedAt),
	}
	if t.LastAutoFailedAt != nil {
		pb.LastAutoFailedAt = timestamppb.New(*t.LastAutoFailedAt)
	}
	if t.DueAt != nil {
		pb.DueAt = timestamppb.New(*t.DueAt)
	}
	if t.ArchivedAt != nil {
		pb.ArchivedAt = timestamppb.New(*t.ArchivedAt)
	}
	return pb, t.ID, nil
}

func taskRowToProto(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, t taskRow) (*taskv1.Task, error) {
	pos, err := PositionFromPGNumeric(t.Position)
	if err != nil {
		return nil, err
	}
	pb := &taskv1.Task{
		Id:                t.ID.String(),
		BoardId:           t.BoardID.String(),
		WorkspaceId:       t.WorkspaceID.String(),
		ColumnId:          t.ColumnID.String(),
		Title:             t.Title,
		Description:       derefString(t.Description),
		Priority:          taskPriorityToProto(t.Priority),
		Position:          pos.String(),
		AssigneeAgentId:   uuidPtrToString(t.AssigneeAgentID),
		WorktreeId:        uuidPtrToString(t.WorktreeID),
		ActiveSessionId:   uuidPtrToString(t.ActiveSessionID),
		ParentTaskId:      uuidPtrToString(t.ParentTaskID),
		PreferredDeviceId: uuidPtrToString(t.PreferredDeviceID),
		ReviewNote:        derefString(t.ReviewNote),
		AutoRetryCount:    int32(t.AutoRetryCount),
		MetadataJson:      string(t.Metadata),
		CreatedAt:         timestamppb.New(t.CreatedAt),
		UpdatedAt:         timestamppb.New(t.UpdatedAt),
	}
	if t.LastAutoFailedAt != nil {
		pb.LastAutoFailedAt = timestamppb.New(*t.LastAutoFailedAt)
	}
	if t.DueAt != nil {
		pb.DueAt = timestamppb.New(*t.DueAt)
	}
	if t.ArchivedAt != nil {
		pb.ArchivedAt = timestamppb.New(*t.ArchivedAt)
	}
	if err := hydrateTaskTagsTx(ctx, tx, workspaceID, []*taskv1.Task{pb}, []uuid.UUID{t.ID}); err != nil {
		return nil, err
	}
	return pb, nil
}

func hydrateTaskTagsTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, tasks []*taskv1.Task, taskIDs []uuid.UUID) error {
	if len(tasks) == 0 || len(taskIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT
			l.task_id, l.tag_id, g.name, g.color, l.source,
			l.confidence, l.classifier_run_id, l.reason, l.created_at
		FROM task_tag_links l
		JOIN task_tags g ON g.id = l.tag_id
		WHERE l.workspace_id = $1 AND l.task_id = ANY($2::uuid[])
		ORDER BY l.created_at ASC, g.name ASC, l.tag_id ASC`,
		workspaceID, taskIDs,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	byTask := make(map[string][]*taskv1.TaskTagLink, len(tasks))
	for rows.Next() {
		var (
			taskID, tagID uuid.UUID
			tagName       string
			tagColor      string
			source        string
			confidence    pgtype.Numeric
			runID         *uuid.UUID
			reason        *string
			createdAt     time.Time
		)
		if err := rows.Scan(&taskID, &tagID, &tagName, &tagColor, &source, &confidence, &runID, &reason, &createdAt); err != nil {
			return err
		}
		confStr := ""
		if confidence.Valid && confidence.Int != nil {
			confStr = formatPGNumeric(confidence)
		}
		byTask[taskID.String()] = append(byTask[taskID.String()], &taskv1.TaskTagLink{
			TaskId:          taskID.String(),
			TagId:           tagID.String(),
			TagName:         tagName,
			TagColor:        tagColor,
			Source:          tagSourceToProto(source),
			Confidence:      confStr,
			ClassifierRunId: uuidPtrToString(runID),
			Reason:          derefString(reason),
			CreatedAt:       timestamppb.New(createdAt),
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range tasks {
		t.Tags = byTask[t.GetId()]
	}
	return nil
}

func scanTaskEventRow(row rowScanner) (*taskv1.TaskEvent, error) {
	var (
		id, wsID, taskID     uuid.UUID
		actorType, eventType string
		actorAgent, actorDev *uuid.UUID
		actorUser            *uuid.UUID
		fromColID, toColID   *uuid.UUID
		payloadBytes         []byte
		createdAt            time.Time
	)
	if err := row.Scan(
		&id, &wsID, &taskID, &actorType, &actorAgent, &actorDev,
		&actorUser, &eventType, &fromColID, &toColID, &payloadBytes, &createdAt,
	); err != nil {
		return nil, err
	}
	return &taskv1.TaskEvent{
		Id:            id.String(),
		WorkspaceId:   wsID.String(),
		TaskId:        taskID.String(),
		ActorType:     actorTypeToProto(actorType),
		ActorAgentId:  uuidPtrToString(actorAgent),
		ActorDeviceId: uuidPtrToString(actorDev),
		ActorUserId:   uuidPtrToString(actorUser),
		EventType:     taskEventTypeToProto(eventType),
		FromColumnId:  uuidPtrToString(fromColID),
		ToColumnId:    uuidPtrToString(toColID),
		PayloadJson:   string(payloadBytes),
		CreatedAt:     timestamppb.New(createdAt),
	}, nil
}

func buildStartSessionResponse(sessionID uuid.UUID, status string, pbTask *taskv1.Task, deadlineAt *time.Time) *taskv1.StartTaskSessionResponse {
	resp := &taskv1.StartTaskSessionResponse{
		SessionId:     sessionID.String(),
		SessionStatus: status,
		Task:          pbTask,
	}
	if deadlineAt != nil {
		resp.ExecutionDeadlineAt = timestamppb.New(*deadlineAt)
	}
	return resp
}

// buildQueuedSessionResponse returns the offline-queue variant of the start
// response. No execution deadline exists until the dispatcher claims the
// session, so it is intentionally left unset.
func buildQueuedSessionResponse(sessionID uuid.UUID, reason string, pbTask *taskv1.Task) *taskv1.StartTaskSessionResponse {
	return &taskv1.StartTaskSessionResponse{
		SessionId:       sessionID.String(),
		SessionStatus:   "queued",
		Task:            pbTask,
		Queued:          true,
		QueuedSessionId: sessionID.String(),
		QueueReason:     reason,
	}
}

func resolveRequiredWorkspaceID(ctxWS *uuid.UUID, bodyWS string) (uuid.UUID, error) {
	b := strings.TrimSpace(bodyWS)
	if b != "" {
		id, err := uuid.Parse(b)
		if err != nil || id == uuid.Nil {
			return uuid.Nil, errors.New("invalid workspace_id")
		}
		if ctxWS != nil && *ctxWS != id {
			return uuid.Nil, errors.New("X-Workspace-Id header does not match request workspace_id")
		}
		return id, nil
	}
	if ctxWS != nil && *ctxWS != uuid.Nil {
		return *ctxWS, nil
	}
	return uuid.Nil, errors.New("workspace_id is required")
}

func parseOptionalUUID(raw string, field string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	id, err := uuid.Parse(trimmed)
	if err != nil || id == uuid.Nil {
		return nil, fmt.Errorf("invalid %s", field)
	}
	return &id, nil
}

func normalizeAndRedactJSON(raw string, field string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []byte("{}"), nil
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("%s must be valid JSON", field)
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	if !json.Valid(redacted) {
		return nil, fmt.Errorf("%s failed redaction validation", field)
	}
	return redacted, nil
}

func mapBoardError(err error) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	if errors.Is(err, db.ErrMissingPrincipal) || errors.Is(err, db.ErrMissingWorkspaceID) {
		return connect.NewError(connect.CodeUnauthenticated, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, errors.New(pgErr.Message))
		case "23503", "23514":
			return connect.NewError(connect.CodeInvalidArgument, errors.New(pgErr.Message))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}

// mapStartRouteError translates deps queue/routing errors into RPC codes. Start
// gating runs first, so these mostly surface device/agent routing conflicts.
func mapStartRouteError(err error) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	switch {
	case errors.Is(err, ErrDepsTaskNotFound):
		return connect.NewError(connect.CodeNotFound, ErrTaskNotFound)
	case errors.Is(err, ErrDepsUnauthenticated):
		return connect.NewError(connect.CodeUnauthenticated, err)
	case errors.Is(err, ErrDepsWorkspaceMismatch):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrDeviceNotEligible), errors.Is(err, ErrNoEligibleDevice),
		errors.Is(err, ErrNoAgentAvailable), errors.Is(err, ErrStartBlocked),
		errors.Is(err, ErrStartOverrideTokenMismatch), errors.Is(err, ErrStartOverrideMissing),
		errors.Is(err, ErrStartOverrideNotRequired), errors.Is(err, ErrTaskArchived),
		errors.Is(err, ErrTaskBusy):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return mapBoardError(err)
}

func newUUIDv7() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil {
		return id
	}
	return uuid.New()
}

func normalizePageSize(n int32) int {
	if n <= 0 {
		return defaultPageSize
	}
	if n > maxPageSize {
		return maxPageSize
	}
	return int(n)
}

func encodePageOffset(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodePageOffset(token string) (int, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid page_token")
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("invalid page_token")
	}
	return offset, nil
}

func uuidPtrEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func uuidPtrToString(p *uuid.UUID) string {
	if p == nil || *p == uuid.Nil {
		return ""
	}
	return p.String()
}

func formatPGNumeric(n pgtype.Numeric) string {
	if !n.Valid || n.Int == nil {
		return ""
	}
	s := n.Int.String()
	if n.Exp >= 0 {
		return s + strings.Repeat("0", int(n.Exp))
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	dec := int(-n.Exp)
	if len(s) <= dec {
		s = strings.Repeat("0", dec-len(s)+1) + s
	}
	idx := len(s) - dec
	out := s[:idx] + "." + s[idx:]
	if neg {
		return "-" + out
	}
	return out
}

func columnCategoryToProto(c string) taskv1.ColumnCategory {
	switch c {
	case "backlog":
		return taskv1.ColumnCategory_COLUMN_CATEGORY_BACKLOG
	case "ready":
		return taskv1.ColumnCategory_COLUMN_CATEGORY_READY
	case "active":
		return taskv1.ColumnCategory_COLUMN_CATEGORY_ACTIVE
	case "review":
		return taskv1.ColumnCategory_COLUMN_CATEGORY_REVIEW
	case "done":
		return taskv1.ColumnCategory_COLUMN_CATEGORY_DONE
	default:
		return taskv1.ColumnCategory_COLUMN_CATEGORY_UNSPECIFIED
	}
}

func taskPriorityFromProto(p taskv1.TaskPriority) (string, error) {
	switch p {
	case taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED, taskv1.TaskPriority_TASK_PRIORITY_P2:
		return "P2", nil
	case taskv1.TaskPriority_TASK_PRIORITY_P0:
		return "P0", nil
	case taskv1.TaskPriority_TASK_PRIORITY_P1:
		return "P1", nil
	case taskv1.TaskPriority_TASK_PRIORITY_P3:
		return "P3", nil
	default:
		return "", errors.New("invalid priority")
	}
}

func taskPriorityToProto(p string) taskv1.TaskPriority {
	switch p {
	case "P0":
		return taskv1.TaskPriority_TASK_PRIORITY_P0
	case "P1":
		return taskv1.TaskPriority_TASK_PRIORITY_P1
	case "P2":
		return taskv1.TaskPriority_TASK_PRIORITY_P2
	case "P3":
		return taskv1.TaskPriority_TASK_PRIORITY_P3
	default:
		return taskv1.TaskPriority_TASK_PRIORITY_UNSPECIFIED
	}
}

func actorTypeToDB(a taskv1.ActorType) string {
	switch a {
	case taskv1.ActorType_ACTOR_TYPE_USER:
		return "user"
	case taskv1.ActorType_ACTOR_TYPE_AGENT:
		return "agent"
	default:
		return "system"
	}
}

func actorTypeToProto(a string) taskv1.ActorType {
	switch a {
	case "user":
		return taskv1.ActorType_ACTOR_TYPE_USER
	case "agent":
		return taskv1.ActorType_ACTOR_TYPE_AGENT
	case "system":
		return taskv1.ActorType_ACTOR_TYPE_SYSTEM
	default:
		return taskv1.ActorType_ACTOR_TYPE_UNSPECIFIED
	}
}

func tagSourceToProto(s string) taskv1.TagSource {
	switch s {
	case "user":
		return taskv1.TagSource_TAG_SOURCE_USER
	case "agent":
		return taskv1.TagSource_TAG_SOURCE_AGENT
	case "classifier":
		return taskv1.TagSource_TAG_SOURCE_CLASSIFIER
	default:
		return taskv1.TagSource_TAG_SOURCE_UNSPECIFIED
	}
}

func taskEventTypeToDB(t taskv1.TaskEventType) string {
	switch t {
	case taskv1.TaskEventType_TASK_EVENT_TYPE_CREATED:
		return "created"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED:
		return "updated"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_MOVED:
		return "moved"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_ASSIGNED:
		return "assigned"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_STARTED:
		return "session_started"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_WAITING_APPROVAL:
		return "session_waiting_approval"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_COMPLETED:
		return "session_completed"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_FAILED:
		return "session_failed"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_ABORTED:
		return "session_aborted"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_CANCELLED:
		return "session_cancelled"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_REAPED:
		return "session_reaped"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_WIP_OVERRIDE:
		return "wip_override"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_REVIEW_REJECTED:
		return "review_rejected"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_ARCHIVED:
		return "archived"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_UNARCHIVED:
		return "unarchived"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED:
		return "tag_added"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED:
		return "tag_removed"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED:
		return "tag_dismissed"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_CLASSIFICATION_APPLIED:
		return "classification_applied"
	case taskv1.TaskEventType_TASK_EVENT_TYPE_CLASSIFICATION_FAILED:
		return "classification_failed"
	default:
		return "updated"
	}
}

func taskEventTypeToProto(t string) taskv1.TaskEventType {
	switch t {
	case "created":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_CREATED
	case "updated":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_UPDATED
	case "moved":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_MOVED
	case "assigned":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_ASSIGNED
	case "session_started":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_STARTED
	case "session_waiting_approval":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_WAITING_APPROVAL
	case "session_completed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_COMPLETED
	case "session_failed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_FAILED
	case "session_aborted":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_ABORTED
	case "session_cancelled":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_CANCELLED
	case "session_reaped":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_SESSION_REAPED
	case "wip_override":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_WIP_OVERRIDE
	case "review_rejected":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_REVIEW_REJECTED
	case "archived":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_ARCHIVED
	case "unarchived":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_UNARCHIVED
	case "tag_added":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED
	case "tag_removed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED
	case "tag_dismissed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED
	case "classification_applied":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_CLASSIFICATION_APPLIED
	case "classification_failed":
		return taskv1.TaskEventType_TASK_EVENT_TYPE_CLASSIFICATION_FAILED
	default:
		return taskv1.TaskEventType_TASK_EVENT_TYPE_UNSPECIFIED
	}
}
