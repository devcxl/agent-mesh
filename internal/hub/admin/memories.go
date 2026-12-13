package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
)

// memoryAuditWorkspace maps the sentinel uuid.Nil (global memory) to a NULL
// workspace audit row.
func memoryAuditWorkspace(workspaceID uuid.UUID) *uuid.UUID {
	if workspaceID == uuid.Nil {
		return nil
	}
	id := workspaceID
	return &id
}

// ListMemories lists active workspace memories (plus global rows by default) or
// global memories only. Workspace reads require membership; global-only reads
// require a system owner/admin.
func (s *Service) ListMemories(
	ctx context.Context,
	req *connect.Request[adminv1.ListMemoriesRequest],
) (*connect.Response[adminv1.ListMemoriesResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}
	memoryType, err := memoryTypeFilter(req.Msg.GetMemoryType())
	if err != nil {
		return nil, err
	}
	trustLevel, err := trustLevelFilter(req.Msg.GetTrustLevel())
	if err != nil {
		return nil, err
	}
	includeGlobal := true
	if req.Msg.IncludeGlobal != nil {
		includeGlobal = req.Msg.GetIncludeGlobal()
	}
	query := queryPtr(req.Msg.GetQuery())

	wsRaw := strings.TrimSpace(req.Msg.GetWorkspaceId())
	resp := &adminv1.ListMemoriesResponse{}

	var txErr error
	if wsRaw == "" {
		txErr = s.withSystemAdmin(ctx, *p.UserID, func(ctx context.Context, tx pgx.Tx) error {
			q := db.New(tx)
			params := db.AdminListGlobalMemoriesParams{
				MemoryType: memoryType, TrustLevel: trustLevel, Query: query,
				PageLimit: limit, PageOffset: offset,
			}
			countParams := db.AdminCountGlobalMemoriesParams{
				MemoryType: memoryType, TrustLevel: trustLevel, Query: query,
			}
			if req.Msg.GetIncludeSuperseded() {
				rows, err := q.AdminListGlobalMemoriesAll(ctx, db.AdminListGlobalMemoriesAllParams(params))
				if err != nil {
					return fmt.Errorf("list global memories: %w", err)
				}
				total, err := q.AdminCountGlobalMemoriesAll(ctx, db.AdminCountGlobalMemoriesAllParams(countParams))
				if err != nil {
					return fmt.Errorf("count global memories: %w", err)
				}
				appendGlobalMemoryRowsAll(&resp.Memories, rows)
				resp.TotalCount = total
				return nil
			}
			rows, err := q.AdminListGlobalMemories(ctx, params)
			if err != nil {
				return fmt.Errorf("list global memories: %w", err)
			}
			total, err := q.AdminCountGlobalMemories(ctx, countParams)
			if err != nil {
				return fmt.Errorf("count global memories: %w", err)
			}
			appendGlobalMemoryRows(&resp.Memories, rows)
			resp.TotalCount = total
			return nil
		})
	} else {
		wsID, err := resolveWorkspaceID(p, wsRaw)
		if err != nil {
			return nil, err
		}
		txErr = s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
			q := db.New(tx)
			params := db.AdminListWorkspaceMemoriesParams{
				WorkspaceID: pgUUID(wsID), IncludeGlobal: includeGlobal,
				MemoryType: memoryType, TrustLevel: trustLevel, Query: query,
				PageLimit: limit, PageOffset: offset,
			}
			countParams := db.AdminCountWorkspaceMemoriesParams{
				WorkspaceID: pgUUID(wsID), IncludeGlobal: includeGlobal,
				MemoryType: memoryType, TrustLevel: trustLevel, Query: query,
			}
			if req.Msg.GetIncludeSuperseded() {
				rows, err := q.AdminListWorkspaceMemoriesAll(ctx, db.AdminListWorkspaceMemoriesAllParams(params))
				if err != nil {
					return fmt.Errorf("list workspace memories: %w", err)
				}
				total, err := q.AdminCountWorkspaceMemoriesAll(ctx, db.AdminCountWorkspaceMemoriesAllParams(countParams))
				if err != nil {
					return fmt.Errorf("count workspace memories: %w", err)
				}
				appendWorkspaceMemoryRowsAll(&resp.Memories, rows)
				resp.TotalCount = total
				return nil
			}
			rows, err := q.AdminListWorkspaceMemories(ctx, params)
			if err != nil {
				return fmt.Errorf("list workspace memories: %w", err)
			}
			total, err := q.AdminCountWorkspaceMemories(ctx, countParams)
			if err != nil {
				return fmt.Errorf("count workspace memories: %w", err)
			}
			appendWorkspaceMemoryRows(&resp.Memories, rows)
			resp.TotalCount = total
			return nil
		})
	}
	if txErr != nil {
		return nil, adminTxError(txErr, "list memories failed")
	}
	return connect.NewResponse(resp), nil
}

// SearchMemories runs the shared hybrid retriever for one workspace. Only the
// text modality is exercised (the request carries no embedding), but the
// retriever still fuses both candidate sources and returns RRF scores. Workspace
// scoping is enforced by RLS and the explicit workspace predicate in every
// candidate query.
func (s *Service) SearchMemories(
	ctx context.Context,
	req *connect.Request[adminv1.SearchMemoriesRequest],
) (*connect.Response[adminv1.SearchMemoriesResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Msg.GetQuery())
	if query == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("query is required"))
	}
	if len([]rune(query)) > memory.MaxQueryRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("query is too long"))
	}
	limit := req.Msg.GetLimit()
	if limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if limit == 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	includeGlobal := true
	if req.Msg.IncludeGlobal != nil {
		includeGlobal = req.Msg.GetIncludeGlobal()
	}
	trustLevel, err := trustLevelFilter(req.Msg.GetTrustLevel())
	if err != nil {
		return nil, err
	}
	var trustLevels []string
	if trustLevel != nil {
		trustLevels = []string{*trustLevel}
	}

	resp := &adminv1.SearchMemoriesResponse{}
	txErr := s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		result, err := s.retriever.SearchTx(ctx, tx, memory.SearchRequest{
			WorkspaceID:   wsID,
			QueryText:     query,
			Limit:         int(limit),
			TrustLevels:   trustLevels,
			ExcludeGlobal: !includeGlobal,
		})
		if err != nil {
			switch {
			case errors.Is(err, memory.ErrEmptyQuery),
				errors.Is(err, memory.ErrInvalidInput),
				errors.Is(err, memory.ErrEmbeddingBindingMissing),
				errors.Is(err, memory.ErrEmbeddingDimensions):
				return connect.NewError(connect.CodeInvalidArgument, err)
			default:
				return fmt.Errorf("search memories: %w", err)
			}
		}
		if len(result.Hits) == 0 {
			return nil
		}
		ids := make([]pgtype.UUID, 0, len(result.Hits))
		for _, hit := range result.Hits {
			ids = append(ids, pgUUID(hit.MemoryID))
		}
		rows, err := db.New(tx).AdminGetMemoriesByIDs(ctx, db.AdminGetMemoriesByIDsParams{
			MemoryIds: ids, WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			return fmt.Errorf("load searched memories: %w", err)
		}
		byID := make(map[uuid.UUID]*adminv1.MemoryProjection, len(rows))
		for _, row := range rows {
			byID[uuid.UUID(row.Memory.ID.Bytes)] = projectMemory(row.Memory, row.HasEmbedding)
		}
		for _, hit := range result.Hits {
			projection, ok := byID[hit.MemoryID]
			if !ok {
				continue
			}
			resp.Memories = append(resp.Memories, &adminv1.ScoredMemory{
				Memory: projection,
				Score:  hit.RRFScore,
			})
		}
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "search memories failed")
	}
	return connect.NewResponse(resp), nil
}

// DeleteMemory soft-deletes a memory by expiring it. The row (and its content)
// is preserved for audit; retrieval and default listings stop returning it.
func (s *Service) DeleteMemory(
	ctx context.Context,
	req *connect.Request[adminv1.DeleteMemoryRequest],
) (*connect.Response[adminv1.DeleteMemoryResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	memoryID, err := parseMemoryID(req.Msg.GetMemoryId())
	if err != nil {
		return nil, err
	}
	key, err := normalizeIdempotencyKey(req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}

	wsID, global, err := resolveMemoryTarget(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	resp := &adminv1.DeleteMemoryResponse{}

	run := func(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
		if workspaceID != uuid.Nil && key != "" {
			hash := memoryIdempotencyHash(workspaceID, memoryID, "admin.memory.delete", "")
			cached, replay, err := claimAdminIdempotency(ctx, tx, workspaceID, key, "admin.memory.delete", hash)
			if err != nil {
				return err
			}
			if replay {
				var payload deleteMemoryPayload
				if err := json.Unmarshal(cached, &payload); err != nil {
					return fmt.Errorf("decode cached delete response: %w", err)
				}
				resp.Deleted = payload.Deleted
				return nil
			}
		}
		target := pgtype.UUID{}
		if !global {
			target = pgUUID(workspaceID)
		}
		_, err := db.New(tx).AdminExpireMemory(ctx, db.AdminExpireMemoryParams{
			MemoryID: pgUUID(memoryID), WorkspaceID: target,
		})
		switch {
		case err == nil:
			resp.Deleted = true
		case errors.Is(err, pgx.ErrNoRows):
			resp.Deleted = false
		default:
			return fmt.Errorf("expire memory: %w", err)
		}
		if resp.Deleted {
			wsPtr := memoryAuditWorkspace(workspaceID)
			memoryIDCopy := memoryID
			if err := audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  wsPtr,
				Source:       audit.SourceMemory,
				EventType:    "memory.deleted",
				Actor:        audit.UserActor(*p.UserID),
				ResourceType: "memory",
				ResourceID:   &memoryIDCopy,
				Summary:      "memory soft-deleted",
			}); err != nil {
				return err
			}
		}
		if workspaceID != uuid.Nil && key != "" {
			raw, err := json.Marshal(deleteMemoryPayload{Deleted: resp.Deleted})
			if err != nil {
				return err
			}
			return completeAdminIdempotency(ctx, tx, workspaceID, key, raw)
		}
		return nil
	}

	var txErr error
	if global {
		txErr = s.withSystemAdmin(ctx, *p.UserID, func(ctx context.Context, tx pgx.Tx) error {
			return run(ctx, tx, uuid.Nil)
		})
	} else {
		txErr = s.withWorkspaceWrite(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
			return run(ctx, tx, wsID)
		})
	}
	if txErr != nil {
		if errors.Is(txErr, errAdminIdempotencyConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, txErr)
		}
		return nil, adminTxError(txErr, "delete memory failed")
	}
	return connect.NewResponse(resp), nil
}

// VerifyMemory updates a memory's trust level to verified or unverified.
func (s *Service) VerifyMemory(
	ctx context.Context,
	req *connect.Request[adminv1.VerifyMemoryRequest],
) (*connect.Response[adminv1.VerifyMemoryResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	memoryID, err := parseMemoryID(req.Msg.GetMemoryId())
	if err != nil {
		return nil, err
	}
	trustLevel, err := verifyTrustLevelFromProto(req.Msg.GetTrustLevel())
	if err != nil {
		return nil, err
	}
	key, err := normalizeIdempotencyKey(req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	wsID, global, err := resolveMemoryTarget(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	resp := &adminv1.VerifyMemoryResponse{}
	run := func(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) error {
		if workspaceID != uuid.Nil && key != "" {
			hash := memoryIdempotencyHash(workspaceID, memoryID, "admin.memory.verify", trustLevel)
			cached, replay, err := claimAdminIdempotency(ctx, tx, workspaceID, key, "admin.memory.verify", hash)
			if err != nil {
				return err
			}
			if replay {
				var projection adminv1.MemoryProjection
				if err := json.Unmarshal(cached, &projection); err != nil {
					return fmt.Errorf("decode cached verify response: %w", err)
				}
				resp.Memory = &projection
				return nil
			}
		}
		target := pgtype.UUID{}
		if !global {
			target = pgUUID(workspaceID)
		}
		_, err := db.New(tx).AdminVerifyMemory(ctx, db.AdminVerifyMemoryParams{
			MemoryID: pgUUID(memoryID), WorkspaceID: target, TrustLevel: trustLevel,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("memory not found"))
			}
			return fmt.Errorf("verify memory: %w", err)
		}
		rows, err := db.New(tx).AdminGetMemoriesByIDs(ctx, db.AdminGetMemoriesByIDsParams{
			MemoryIds: []pgtype.UUID{pgUUID(memoryID)}, WorkspaceID: target,
		})
		if err != nil {
			return fmt.Errorf("reload verified memory: %w", err)
		}
		if len(rows) != 1 {
			return connect.NewError(connect.CodeNotFound, errors.New("memory not found"))
		}
		eventType := "memory.unverified"
		if trustLevel == "verified" {
			eventType = "memory.verified"
		}
		wsPtr := memoryAuditWorkspace(workspaceID)
		memoryIDCopy := memoryID
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  wsPtr,
			Source:       audit.SourceMemory,
			EventType:    eventType,
			Actor:        audit.UserActor(*p.UserID),
			ResourceType: "memory",
			ResourceID:   &memoryIDCopy,
			Summary:      eventType,
			Payload:      map[string]any{"trust_level": trustLevel},
		}); err != nil {
			return err
		}
		projection := projectMemory(rows[0].Memory, rows[0].HasEmbedding)
		resp.Memory = projection
		if workspaceID != uuid.Nil && key != "" {
			raw, err := json.Marshal(projection)
			if err != nil {
				return err
			}
			return completeAdminIdempotency(ctx, tx, workspaceID, key, raw)
		}
		return nil
	}

	var txErr error
	if global {
		txErr = s.withSystemAdmin(ctx, *p.UserID, func(ctx context.Context, tx pgx.Tx) error {
			return run(ctx, tx, uuid.Nil)
		})
	} else {
		txErr = s.withWorkspaceWrite(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
			return run(ctx, tx, wsID)
		})
	}
	if txErr != nil {
		if errors.Is(txErr, errAdminIdempotencyConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, txErr)
		}
		return nil, adminTxError(txErr, "verify memory failed")
	}
	return connect.NewResponse(resp), nil
}

type deleteMemoryPayload struct {
	Deleted bool `json:"deleted"`
}

func resolveMemoryTarget(p auth.Principal, rawWorkspace string) (uuid.UUID, bool, error) {
	trimmed := strings.TrimSpace(rawWorkspace)
	if trimmed == "" {
		return uuid.Nil, true, nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, false, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
	}
	if p.WorkspaceID != nil && *p.WorkspaceID != parsed {
		return uuid.Nil, false, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	return parsed, false, nil
}

func parseMemoryID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid memory_id"))
	}
	return id, nil
}

func normalizeIdempotencyKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if len(key) > maxIdempotencyKeyLen {
		return "", connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("idempotency_key exceeds %d characters", maxIdempotencyKeyLen))
	}
	return key, nil
}
