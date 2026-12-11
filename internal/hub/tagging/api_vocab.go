package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var tagColorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// ListTags returns the workspace vocabulary, optionally including archived tags.
func (a *API) ListTags(
	ctx context.Context,
	req *connect.Request[taggingv1.ListTagsRequest],
) (*connect.Response[taggingv1.ListTagsResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	var rows []db.TaskTag
	err = db.WithScopeReadOnlyTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var qErr error
		rows, qErr = db.New(tx).TaggingListTags(ctx, db.TaggingListTagsParams{
			WorkspaceID:     uuidToPG(workspaceID),
			IncludeArchived: req.Msg.GetIncludeArchived(),
		})
		return qErr
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	resp := &taggingv1.ListTagsResponse{Tags: make([]*taskv1.TaskTag, 0, len(rows))}
	for _, row := range rows {
		resp.Tags = append(resp.Tags, tagToProto(row))
	}
	return connect.NewResponse(resp), nil
}

// UpsertTag creates a tag, or updates the tag identified by tag_id / matching
// name. Archived tags with the same name are restored (bumping vocab version).
func (a *API) UpsertTag(
	ctx context.Context,
	req *connect.Request[taggingv1.UpsertTagRequest],
) (*connect.Response[taggingv1.UpsertTagResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" || len(name) > maxTagNameLen {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("name must be 1..%d characters", maxTagNameLen))
	}
	color := strings.TrimSpace(req.Msg.GetColor())
	if color == "" {
		color = defaultTagColor
	}
	if !tagColorPattern.MatchString(color) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("color must be a #RRGGBB hex string"))
	}
	metadata, err := normalizeTagMetadata(req.Msg.GetMetadataJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tagID, err := optionalUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	parentTagID, err := optionalUUIDField(req.Msg.GetParentTagId(), "parent_tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if parentTagID != nil && tagID != nil && *parentTagID == *tagID {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("parent_tag_id must differ from tag_id"))
	}
	description := strings.TrimSpace(req.Msg.GetDescription())

	var resp *taggingv1.UpsertTagResponse
	var idemKey string
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.UpsertTagResponse{}
			replayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.upsert_tag",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = cached
				return nil
			}
		}
		q := db.New(tx)
		// Serialise hierarchy mutations per workspace so two concurrent
		// parent updates cannot each pass the recursive ancestry check and
		// commit A -> B -> A.
		if err := q.TaggingLockPolicy(ctx, "agent_mesh.tagging.vocab:"+workspaceID.String()); err != nil {
			return err
		}
		if parentTagID != nil {
			if _, err := q.TaggingTagByID(ctx, db.TaggingTagByIDParams{
				ID: uuidToPG(*parentTagID), WorkspaceID: uuidToPG(workspaceID),
			}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("%w: parent_tag_id", ErrTagNotFound)
				}
				return err
			}
		}

		var created bool
		var tag db.TaskTag
		updateExisting := func(id uuid.UUID) error {
			if parentTagID != nil {
				// Reject any cycle, not only direct self-reference: setting
				// parent P on tag T is invalid when T appears in P's ancestry
				// (T -> ... -> P -> T). The recursive walk runs in this tx.
				cycle, err := q.TaggingTagAncestryContains(ctx, db.TaggingTagAncestryContainsParams{
					ParentID:    uuidToPG(*parentTagID),
					WorkspaceID: uuidToPG(workspaceID),
					AncestorID:  uuidToPG(id),
				})
				if err != nil {
					return err
				}
				if cycle {
					return ErrTagCycle
				}
			}
			updated, err := q.TaggingUpdateTag(ctx, db.TaggingUpdateTagParams{
				Name:        name,
				Description: description,
				Color:       color,
				ParentTagID: uuidPtrToPG(parentTagID),
				Metadata:    metadata,
				ID:          uuidToPG(id),
				WorkspaceID: uuidToPG(workspaceID),
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrTagNotFound
				}
				return err
			}
			tag = updated
			return nil
		}

		switch {
		case tagID != nil:
			if err := updateExisting(*tagID); err != nil {
				return err
			}
		default:
			existing, err := q.TaggingTagByName(ctx, db.TaggingTagByNameParams{
				WorkspaceID: uuidToPG(workspaceID), Name: name,
			})
			switch {
			case err == nil:
				if err := updateExisting(pgToUUID(existing.ID)); err != nil {
					return err
				}
				if tag.IsArchived {
					restored, err := q.TaggingUnarchiveTag(ctx, db.TaggingUnarchiveTagParams{
						ID: uuidToPG(pgToUUID(tag.ID)), WorkspaceID: uuidToPG(workspaceID),
					})
					if err != nil {
						return err
					}
					tag = restored
				}
			case errors.Is(err, pgx.ErrNoRows):
				inserted, err := q.TaggingInsertTag(ctx, db.TaggingInsertTagParams{
					ID:          uuidToPG(uuid.New()),
					WorkspaceID: uuidToPG(workspaceID),
					Name:        name,
					Description: description,
					Color:       color,
					ParentTagID: uuidPtrToPG(parentTagID),
					Metadata:    metadata,
				})
				if err != nil {
					return err
				}
				tag = inserted
				created = true
			default:
				return err
			}
		}
		resp = &taggingv1.UpsertTagResponse{Tag: tagToProto(tag), Created: created}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	return connect.NewResponse(resp), nil
}

// ArchiveTag archives or restores one tag.
func (a *API) ArchiveTag(
	ctx context.Context,
	req *connect.Request[taggingv1.ArchiveTagRequest],
) (*connect.Response[taggingv1.ArchiveTagResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	tagID, err := parseUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var resp *taggingv1.ArchiveTagResponse
	var idemKey string
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.ArchiveTagResponse{}
			replayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.archive_tag",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = cached
				return nil
			}
		}
		tag, err := db.New(tx).TaggingArchiveTag(ctx, db.TaggingArchiveTagParams{
			Archive: req.Msg.GetArchive(), ID: uuidToPG(tagID), WorkspaceID: uuidToPG(workspaceID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTagNotFound
			}
			return err
		}
		resp = &taggingv1.ArchiveTagResponse{Tag: tagToProto(tag)}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	return connect.NewResponse(resp), nil
}

// normalizeTagMetadata validates metadata_json as a JSON object and redacts it.
func normalizeTagMetadata(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []byte("{}"), nil
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, errors.New("metadata_json must be a JSON object")
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	if !json.Valid(redacted) {
		return []byte("{}"), nil
	}
	return redacted, nil
}
