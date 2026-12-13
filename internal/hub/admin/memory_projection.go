package admin

import (
	"errors"
	"fmt"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func appendWorkspaceMemoryRows(dst *[]*adminv1.MemoryProjection, rows []db.AdminListWorkspaceMemoriesRow) {
	for _, row := range rows {
		*dst = append(*dst, projectMemory(row.Memory, row.HasEmbedding))
	}
}

func appendWorkspaceMemoryRowsAll(dst *[]*adminv1.MemoryProjection, rows []db.AdminListWorkspaceMemoriesAllRow) {
	for _, row := range rows {
		*dst = append(*dst, projectMemory(row.Memory, row.HasEmbedding))
	}
}

func appendGlobalMemoryRows(dst *[]*adminv1.MemoryProjection, rows []db.AdminListGlobalMemoriesRow) {
	for _, row := range rows {
		*dst = append(*dst, projectMemory(row.Memory, row.HasEmbedding))
	}
}

func appendGlobalMemoryRowsAll(dst *[]*adminv1.MemoryProjection, rows []db.AdminListGlobalMemoriesAllRow) {
	for _, row := range rows {
		*dst = append(*dst, projectMemory(row.Memory, row.HasEmbedding))
	}
}

func projectMemory(m db.Memory, hasEmbedding bool) *adminv1.MemoryProjection {
	embeddingModelCode := ""
	if m.EmbeddingModelCode != nil {
		embeddingModelCode = *m.EmbeddingModelCode
	}
	return &adminv1.MemoryProjection{
		Id:                     pgUUIDString(m.ID),
		WorkspaceId:            pgUUIDString(m.WorkspaceID),
		MemoryType:             memoryTypeToProto(m.MemoryType),
		Content:                m.Content,
		Importance:             int32(m.Importance),
		Confidence:             float64(m.Confidence),
		TrustLevel:             trustLevelToProto(m.TrustLevel),
		EmbeddingModelCode:     embeddingModelCode,
		HasEmbedding:           hasEmbedding,
		EmbeddingStatus:        m.EmbeddingStatus,
		EmbeddingErrorRedacted: m.EmbeddingErrorRedacted,
		EmbeddingAttemptedAt:   timestampOrNil(m.EmbeddingAttemptedAt),
		SupersededBy:           pgUUIDString(m.SupersededByID),
		CreatedAt:              timestampOrNil(m.CreatedAt),
		UpdatedAt:              timestampOrNil(m.UpdatedAt),
		ExpiresAt:              timestampOrNil(m.ExpiresAt),
	}
}

func memoryTypeFilter(t adminv1.MemoryType) (*string, error) {
	switch t {
	case adminv1.MemoryType_MEMORY_TYPE_UNSPECIFIED:
		return nil, nil
	case adminv1.MemoryType_MEMORY_TYPE_FACT:
		return strPtr("fact"), nil
	case adminv1.MemoryType_MEMORY_TYPE_PREFERENCE:
		return strPtr("preference"), nil
	case adminv1.MemoryType_MEMORY_TYPE_EPISODIC:
		return strPtr("episodic"), nil
	case adminv1.MemoryType_MEMORY_TYPE_PROCEDURAL:
		return strPtr("procedural"), nil
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported memory_type %s", t))
	}
}

func trustLevelFilter(t adminv1.MemoryTrustLevel) (*string, error) {
	switch t {
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNSPECIFIED:
		return nil, nil
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED:
		return strPtr("verified"), nil
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_AGENT_INFERRED:
		return strPtr("agent_inferred"), nil
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED:
		return strPtr("unverified"), nil
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported trust_level %s", t))
	}
}

func verifyTrustLevelFromProto(t adminv1.MemoryTrustLevel) (string, error) {
	switch t {
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED:
		return "verified", nil
	case adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED:
		return "unverified", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument,
			errors.New("trust_level must be VERIFIED or UNVERIFIED"))
	}
}

func memoryTypeToProto(memoryType string) adminv1.MemoryType {
	switch memoryType {
	case "fact":
		return adminv1.MemoryType_MEMORY_TYPE_FACT
	case "preference":
		return adminv1.MemoryType_MEMORY_TYPE_PREFERENCE
	case "episodic":
		return adminv1.MemoryType_MEMORY_TYPE_EPISODIC
	case "procedural":
		return adminv1.MemoryType_MEMORY_TYPE_PROCEDURAL
	default:
		return adminv1.MemoryType_MEMORY_TYPE_UNSPECIFIED
	}
}

func trustLevelToProto(level string) adminv1.MemoryTrustLevel {
	switch level {
	case "verified":
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED
	case "agent_inferred":
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_AGENT_INFERRED
	case "unverified":
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED
	default:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNSPECIFIED
	}
}

func strPtr(v string) *string { return &v }
