package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ErrSchemaMutated is returned when a server's tools/list schema or descriptions
// change after the initial hash was pinned (Rug Pull / tool poisoning detection).
var ErrSchemaMutated = errors.New("mcp: tool schema mutated after initial discovery")

// Tool is one MCP-advertised tool. Title, OutputSchema and Annotations are part
// of the MCP 2025-06-18 tool definition and are model-visible metadata, so they
// participate in the rug-pull hash just like Name/Description/InputSchema.
type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
}

// HashTools returns a deterministic SHA-256 over every model-visible field of each
// tool, sorted by name.
func HashTools(tools []Tool) (string, error) {
	canonical := make([]Tool, len(tools))
	copy(canonical, tools)
	sort.Slice(canonical, func(i, j int) bool { return canonical[i].Name < canonical[j].Name })
	for i := range canonical {
		normalized, err := normalizeSchema(canonical[i].Name, "inputSchema", canonical[i].InputSchema, true)
		if err != nil {
			return "", err
		}
		canonical[i].InputSchema = normalized
		normalized, err = normalizeSchema(canonical[i].Name, "outputSchema", canonical[i].OutputSchema, false)
		if err != nil {
			return "", err
		}
		canonical[i].OutputSchema = normalized
		normalized, err = normalizeSchema(canonical[i].Name, "annotations", canonical[i].Annotations, false)
		if err != nil {
			return "", err
		}
		canonical[i].Annotations = normalized
	}
	payload, err := json.Marshal(struct {
		Version int    `json:"version"`
		Tools   []Tool `json:"tools"`
	}{Version: 2, Tools: canonical})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// normalizeSchema re-encodes a JSON object with sorted keys so semantically equal
// payloads hash identically. required controls whether a missing value becomes
// the empty object (inputSchema) or stays omitted (outputSchema/annotations).
func normalizeSchema(toolName, field string, raw json.RawMessage, required bool) (json.RawMessage, error) {
	if len(raw) == 0 {
		if required {
			return json.RawMessage(`{}`), nil
		}
		return nil, nil
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, fmt.Errorf("mcp: tool %q %s is not valid JSON: %w", toolName, field, err)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// RugPullGuard pins the first observed tool schema hash per server and rejects
// later mutations.
type RugPullGuard struct {
	mu     sync.Mutex
	hashes map[string]string
}

// NewRugPullGuard constructs an empty guard.
func NewRugPullGuard() *RugPullGuard {
	return &RugPullGuard{hashes: make(map[string]string)}
}

// Verify records the first hash for server and compares subsequent ones.
func (g *RugPullGuard) Verify(server string, tools []Tool) (string, error) {
	hash, err := HashTools(tools)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	previous, ok := g.hashes[server]
	if !ok {
		g.hashes[server] = hash
		return hash, nil
	}
	if previous != hash {
		return previous, fmt.Errorf("%w: server=%s pinned=%s current=%s", ErrSchemaMutated, server, previous, hash)
	}
	return previous, nil
}

// Hash returns the pinned hash for server.
func (g *RugPullGuard) Hash(server string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h, ok := g.hashes[server]
	return h, ok
}

// Reset forgets the pinned hash for server (used after an explicit re-enrollment).
func (g *RugPullGuard) Reset(server string) {
	g.mu.Lock()
	delete(g.hashes, server)
	g.mu.Unlock()
}
