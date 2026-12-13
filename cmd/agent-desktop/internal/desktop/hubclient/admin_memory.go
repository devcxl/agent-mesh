package hubclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
)

// Memory filter constants. "all" and "" both mean "no filter" and map to the
// UNSPECIFIED enum. Scope values select a workspace listing or the global-only
// system listing.
const (
	MemoryFilterAll = "all"

	MemoryScopeWorkspace = "workspace"
	MemoryScopeGlobal    = "global"

	MemoryTypeFact       = "fact"
	MemoryTypePreference = "preference"
	MemoryTypeEpisodic   = "episodic"
	MemoryTypeProcedural = "procedural"

	MemoryTrustVerified      = "verified"
	MemoryTrustAgentInferred = "agent_inferred"
	MemoryTrustUnverified    = "unverified"
)

// Memory is the admin projection of one memory row. Content is plain text; the
// desktop renders it as text and never as markup. IsGlobal reports a
// workspace-less row.
type Memory struct {
	ID                     string
	WorkspaceID            string
	MemoryType             string
	Content                string
	Importance             int32
	Confidence             float64
	TrustLevel             string
	EmbeddingModelCode     string
	HasEmbedding           bool
	EmbeddingStatus        string
	EmbeddingErrorRedacted string
	EmbeddingAttemptedAt   time.Time
	SupersededBy           string
	CreatedAt              time.Time
	UpdatedAt              time.Time
	ExpiresAt              time.Time
}

// IsGlobal reports whether the memory is system-owned (workspace_id IS NULL).
func (m Memory) IsGlobal() bool { return strings.TrimSpace(m.WorkspaceID) == "" }

// EffectiveTrust normalizes the trust level so "agent_inferred" and legacy
// values compare consistently in the view.
func (m Memory) EffectiveTrust() string {
	trust := strings.ToLower(strings.TrimSpace(m.TrustLevel))
	if trust == "" || trust == "unspecified" {
		return MemoryTrustUnverified
	}
	return trust
}

// Memory search modes mirror admin.v1.MemorySearchMode.
const (
	MemorySearchModeHybrid = "hybrid"
	MemorySearchModeText   = "text"
)

// ScoredMemory is one SearchMemories hit with its hybrid retriever score.
type ScoredMemory struct {
	Memory Memory
	Score  float64
}

// MemorySearchResult is SearchMemories' projection: scored hits plus the mode
// the Hub actually used. DegradedReason is non-empty when a configured embedder
// failed and the request fell back to text; it never contains query text.
type MemorySearchResult struct {
	Memories       []ScoredMemory
	SearchMode     string
	DegradedReason string
}

// ReembedResult is one bounded ReembedMemories batch outcome.
type ReembedResult struct {
	Processed int32
	Ready     int32
	Failed    int32
	Skipped   int32
}

// MemoryPage is one page of ListMemories.
type MemoryPage struct {
	Memories []Memory
	Total    int64
}

// ListMemoriesInput filters a memory listing. Scope selects workspace vs
// global-only; empty defaults to the workspace scope.
type ListMemoriesInput struct {
	WorkspaceID       string
	Scope             string
	IncludeGlobal     bool
	MemoryType        string
	TrustLevel        string
	IncludeSuperseded bool
	Query             string
	Limit             int32
	Offset            int32
}

// SearchMemoriesInput filters a hybrid memory search. Search is always
// workspace-scoped; the Hub does not serve a global-only search.
type SearchMemoriesInput struct {
	WorkspaceID   string
	Query         string
	Limit         int32
	IncludeGlobal bool
	TrustLevel    string
}

// ListMemories lists workspace (plus global by default) or global-only
// memories. Global-only requires a system owner/admin; the Hub enforces it.
func (c *Client) ListMemories(ctx context.Context, in ListMemoriesInput) (MemoryPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return MemoryPage{}, err
	}
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	workspaceID := strings.TrimSpace(in.WorkspaceID)
	if scope == MemoryScopeGlobal {
		workspaceID = ""
	}
	memoryType, err := memoryTypeEnum(in.MemoryType)
	if err != nil {
		return MemoryPage{}, err
	}
	trust, err := memoryTrustEnum(in.TrustLevel)
	if err != nil {
		return MemoryPage{}, err
	}
	includeGlobal := in.IncludeGlobal
	req := &adminv1.ListMemoriesRequest{
		WorkspaceId:       workspaceID,
		IncludeGlobal:     &includeGlobal,
		MemoryType:        memoryType,
		TrustLevel:        trust,
		IncludeSuperseded: in.IncludeSuperseded,
		Query:             strings.TrimSpace(in.Query),
		Limit:             in.Limit,
		Offset:            in.Offset,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListMemoriesResponse], error) {
		return c.admin.ListMemories(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return MemoryPage{}, mapAdminError(err)
	}
	page := MemoryPage{Total: resp.GetTotalCount()}
	for _, memory := range resp.GetMemories() {
		page.Memories = append(page.Memories, memoryFromProto(memory))
	}
	return page, nil
}

// SearchMemories runs the Hub's hybrid retriever and returns scored hits plus
// the effective search mode.
func (c *Client) SearchMemories(ctx context.Context, in SearchMemoriesInput) (MemorySearchResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return MemorySearchResult{}, err
	}
	trust, err := memoryTrustEnum(in.TrustLevel)
	if err != nil {
		return MemorySearchResult{}, err
	}
	includeGlobal := in.IncludeGlobal
	req := &adminv1.SearchMemoriesRequest{
		WorkspaceId:   strings.TrimSpace(in.WorkspaceID),
		Query:         strings.TrimSpace(in.Query),
		Limit:         in.Limit,
		IncludeGlobal: &includeGlobal,
		TrustLevel:    trust,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.SearchMemoriesResponse], error) {
		return c.admin.SearchMemories(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return MemorySearchResult{}, mapAdminError(err)
	}
	result := MemorySearchResult{
		Memories:       make([]ScoredMemory, 0, len(resp.GetMemories())),
		SearchMode:     memorySearchModeLabel(resp.GetSearchMode()),
		DegradedReason: resp.GetDegradedReason(),
	}
	for _, hit := range resp.GetMemories() {
		result.Memories = append(result.Memories, ScoredMemory{Memory: memoryFromProto(hit.GetMemory()), Score: hit.GetScore()})
	}
	return result, nil
}

// ReembedMemories re-embeds one bounded batch of active workspace memories that
// are missing a vector or failed/stale. Idempotent: rows already ready on the
// current model code are skipped by the Hub.
func (c *Client) ReembedMemories(ctx context.Context, workspaceID string, limit int32) (ReembedResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return ReembedResult{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ReembedMemoriesResponse], error) {
		return c.admin.ReembedMemories(ctx, c.withAuth(connect.NewRequest(&adminv1.ReembedMemoriesRequest{
			WorkspaceId: strings.TrimSpace(workspaceID),
			Limit:       limit,
		})))
	})
	if err != nil {
		return ReembedResult{}, mapAdminError(err)
	}
	return ReembedResult{
		Processed: resp.GetProcessed(),
		Ready:     resp.GetReady(),
		Failed:    resp.GetFailed(),
		Skipped:   resp.GetSkipped(),
	}, nil
}

// DeleteMemory soft-deletes a memory. Empty workspaceID targets a global row
// and requires a system owner/admin.
func (c *Client) DeleteMemory(ctx context.Context, workspaceID, memoryID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.DeleteMemoryResponse], error) {
		return c.admin.DeleteMemory(ctx, c.withAuth(connect.NewRequest(&adminv1.DeleteMemoryRequest{
			WorkspaceId:    strings.TrimSpace(workspaceID),
			MemoryId:       strings.TrimSpace(memoryID),
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return false, mapAdminError(err)
	}
	return resp.GetDeleted(), nil
}

// VerifyMemory sets a memory's trust level to verified or unverified and
// returns the updated projection.
func (c *Client) VerifyMemory(ctx context.Context, workspaceID, memoryID, trustLevel, idempotencyKey string) (Memory, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Memory{}, err
	}
	trust, err := memoryVerifyEnum(trustLevel)
	if err != nil {
		return Memory{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.VerifyMemoryResponse], error) {
		return c.admin.VerifyMemory(ctx, c.withAuth(connect.NewRequest(&adminv1.VerifyMemoryRequest{
			WorkspaceId:    strings.TrimSpace(workspaceID),
			MemoryId:       strings.TrimSpace(memoryID),
			TrustLevel:     trust,
			IdempotencyKey: idempotencyKey,
		})))
	})
	if err != nil {
		return Memory{}, mapAdminError(err)
	}
	return memoryFromProto(resp.GetMemory()), nil
}

func memoryFromProto(memory *adminv1.MemoryProjection) Memory {
	if memory == nil {
		return Memory{}
	}
	return Memory{
		ID:                     memory.GetId(),
		WorkspaceID:            memory.GetWorkspaceId(),
		MemoryType:             normalizeEnum(memory.GetMemoryType().String(), "MEMORY_TYPE_"),
		Content:                memory.GetContent(),
		Importance:             memory.GetImportance(),
		Confidence:             memory.GetConfidence(),
		TrustLevel:             normalizeEnum(memory.GetTrustLevel().String(), "MEMORY_TRUST_LEVEL_"),
		EmbeddingModelCode:     memory.GetEmbeddingModelCode(),
		HasEmbedding:           memory.GetHasEmbedding(),
		EmbeddingStatus:        strings.ToLower(strings.TrimSpace(memory.GetEmbeddingStatus())),
		EmbeddingErrorRedacted: memory.GetEmbeddingErrorRedacted(),
		EmbeddingAttemptedAt:   timestampTime(memory.GetEmbeddingAttemptedAt()),
		SupersededBy:           memory.GetSupersededBy(),
		CreatedAt:              timestampTime(memory.GetCreatedAt()),
		UpdatedAt:              timestampTime(memory.GetUpdatedAt()),
		ExpiresAt:              timestampTime(memory.GetExpiresAt()),
	}
}

func memorySearchModeLabel(mode adminv1.MemorySearchMode) string {
	switch mode {
	case adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_HYBRID:
		return MemorySearchModeHybrid
	case adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_TEXT:
		return MemorySearchModeText
	default:
		return MemorySearchModeText
	}
}

func memoryTypeEnum(memoryType string) (adminv1.MemoryType, error) {
	switch strings.ToLower(strings.TrimSpace(memoryType)) {
	case "", MemoryFilterAll:
		return adminv1.MemoryType_MEMORY_TYPE_UNSPECIFIED, nil
	case MemoryTypeFact:
		return adminv1.MemoryType_MEMORY_TYPE_FACT, nil
	case MemoryTypePreference:
		return adminv1.MemoryType_MEMORY_TYPE_PREFERENCE, nil
	case MemoryTypeEpisodic:
		return adminv1.MemoryType_MEMORY_TYPE_EPISODIC, nil
	case MemoryTypeProcedural:
		return adminv1.MemoryType_MEMORY_TYPE_PROCEDURAL, nil
	default:
		return adminv1.MemoryType_MEMORY_TYPE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported memory type %q", memoryType)
	}
}

func memoryTrustEnum(trust string) (adminv1.MemoryTrustLevel, error) {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case "", MemoryFilterAll:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNSPECIFIED, nil
	case MemoryTrustVerified:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED, nil
	case MemoryTrustAgentInferred:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_AGENT_INFERRED, nil
	case MemoryTrustUnverified:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED, nil
	default:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNSPECIFIED, fmt.Errorf("hubclient: unsupported memory trust level %q", trust)
	}
}

func memoryVerifyEnum(trust string) (adminv1.MemoryTrustLevel, error) {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case MemoryTrustVerified:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED, nil
	case MemoryTrustUnverified:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED, nil
	default:
		return adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNSPECIFIED, fmt.Errorf("hubclient: unsupported verify trust level %q", trust)
	}
}
