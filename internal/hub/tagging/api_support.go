package tagging

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

func (a *API) resolveScope(ctx context.Context, rawWorkspaceID string) (uuid.UUID, db.Scope, error) {
	workspaceID, err := parseUUIDField(rawWorkspaceID, "workspace_id")
	if err != nil {
		return uuid.Nil, db.Scope{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if a.scopeExtractor == nil {
		return uuid.Nil, db.Scope{}, ErrUnauthenticated
	}
	scope, ok := a.scopeExtractor(ctx)
	if !ok || (scope.UserID == nil && scope.DeviceID == nil) {
		return uuid.Nil, db.Scope{}, ErrUnauthenticated
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != uuid.Nil && *scope.WorkspaceID != workspaceID {
		return uuid.Nil, db.Scope{}, ErrWorkspaceMismatch
	}
	scope.WorkspaceID = &workspaceID
	return workspaceID, scope, nil
}

type storedSuggestion struct {
	TagID        uuid.UUID `json:"-"`
	TagIDSnake   string    `json:"tag_id"`
	TagName      string    `json:"tag_name"`
	Confidence   float64   `json:"confidence"`
	Reason       string    `json:"reason"`
	ProposedName string    `json:"proposed_name"`
}

// findStoredSuggestion resolves the proposal a request refers to. Existing-tag
// matches require tag_id; draft matches fall back to the proposed name.
func findStoredSuggestion(raw []byte, tagID *uuid.UUID, proposedName string) (storedSuggestion, error) {
	var decoded []struct {
		TagID        string  `json:"tag_id"`
		TagName      string  `json:"tag_name"`
		Confidence   float64 `json:"confidence"`
		Reason       string  `json:"reason"`
		ProposedName string  `json:"proposed_name"`
	}
	if err := json.Unmarshal(ensureJSONArray(raw), &decoded); err != nil {
		return storedSuggestion{}, fmt.Errorf("%w: stored suggestions are not valid JSON", ErrInvalidInput)
	}
	proposedKey := strings.ToLower(strings.TrimSpace(proposedName))
	for _, item := range decoded {
		stored := storedSuggestion{
			TagIDSnake: strings.TrimSpace(item.TagID), TagName: item.TagName,
			Confidence: item.Confidence, Reason: item.Reason, ProposedName: item.ProposedName,
		}
		if id, err := uuid.Parse(stored.TagIDSnake); err == nil {
			stored.TagID = id
		}
		if tagID != nil {
			if stored.TagID == *tagID {
				return stored, nil
			}
			continue
		}
		name := stored.ProposedName
		if strings.TrimSpace(name) == "" {
			// Existing-tag suggestions cannot be accepted by name.
			continue
		}
		if proposedKey == "" || strings.ToLower(strings.TrimSpace(name)) == proposedKey {
			stored.ProposedName = name
			return stored, nil
		}
	}
	return storedSuggestion{}, ErrSuggestionNotFound
}

func tagToProto(tag db.TaskTag) *taskv1.TaskTag {
	pb := &taskv1.TaskTag{
		Id:           pgToUUID(tag.ID).String(),
		WorkspaceId:  pgToUUID(tag.WorkspaceID).String(),
		Name:         tag.Name,
		Description:  tag.Description,
		Color:        tag.Color,
		IsArchived:   tag.IsArchived,
		MetadataJson: string(tag.Metadata),
	}
	if tag.ParentTagID.Valid {
		pb.ParentTagId = pgToUUID(tag.ParentTagID).String()
	}
	if tag.CreatedAt.Valid {
		pb.CreatedAt = timestamppb.New(tag.CreatedAt.Time)
	}
	if tag.UpdatedAt.Valid {
		pb.UpdatedAt = timestamppb.New(tag.UpdatedAt.Time)
	}
	return pb
}

func linkRowToProto(row db.TaggingLinkByTaskTagRow) *taskv1.TaskTagLink {
	link := &taskv1.TaskTagLink{
		TaskId:     pgToUUID(row.TaskID).String(),
		TagId:      pgToUUID(row.TagID).String(),
		TagName:    row.TagName,
		TagColor:   row.TagColor,
		Source:     tagSourceFromDB(row.Source),
		Confidence: normalizeConfidence(row.ConfidenceText),
		Reason:     row.Reason,
	}
	if row.ClassifierRunID.Valid {
		link.ClassifierRunId = pgToUUID(row.ClassifierRunID).String()
	}
	if row.CreatedAt.Valid {
		link.CreatedAt = timestamppb.New(row.CreatedAt.Time)
	}
	return link
}

func tagSourceFromDB(raw string) taskv1.TagSource {
	switch raw {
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

func parseUUIDField(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid " + field)
	}
	return id, nil
}

func optionalUUIDField(raw, field string) (*uuid.UUID, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	id, err := parseUUIDField(raw, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func optionalTrimmedString(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// normalizeProposedName is the single normalization point for draft tag names.
// 00010 stores only the trimmed lower-case form so "Bug " and "bug" are one
// dismissal target; the database CHECK constraint enforces the same invariant.
func normalizeProposedName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return "", fmt.Errorf("%w: proposed_name must not be empty", ErrInvalidInput)
	}
	if utf8.RuneCountInString(name) > maxTagNameLen {
		return "", fmt.Errorf("%w: proposed_name must be at most %d characters", ErrInvalidInput, maxTagNameLen)
	}
	return name, nil
}

// resolveDismissTarget enforces the exactly-one-of contract for dismissals.
// It returns the normalized proposed name; tagID is returned unchanged.
func resolveDismissTarget(tagID *uuid.UUID, rawProposedName string) (string, error) {
	hasTag := tagID != nil
	hasName := strings.TrimSpace(rawProposedName) != ""
	if hasTag == hasName {
		if hasTag {
			return "", fmt.Errorf("%w: tag_id and proposed_name are mutually exclusive", ErrInvalidInput)
		}
		return "", fmt.Errorf("%w: tag_id or proposed_name is required", ErrInvalidInput)
	}
	if hasTag {
		return "", nil
	}
	return normalizeProposedName(rawProposedName)
}

// normalizeConfidence renders a stored numeric as the fixed 3-decimal string
// the desktop contract expects, clamping out-of-range values.
func normalizeConfidence(raw string) string {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || value != value {
		return "0.000"
	}
	if value < 0 {
		value = 0
	}
	if value > 1 {
		value = 1
	}
	return strconv.FormatFloat(value, 'f', 3, 64)
}

func confidenceString(value float64) string {
	return strconv.FormatFloat(value, 'f', 6, 64)
}

func encodeOffsetToken(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeOffsetToken(token string) (int, error) {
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
