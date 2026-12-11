package tagging

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// DefaultPolicyCacheTTL bounds how stale a worker's view of the policy can be
// if an update happens in another Hub process and cannot invalidate this cache
// directly. Upserts in the same process invalidate immediately.
const DefaultPolicyCacheTTL = 5 * time.Second

// PolicyCacheConfig configures PolicyCache.
type PolicyCacheConfig struct {
	TTL time.Duration
	Now func() time.Time
}

type policyCacheEntry struct {
	policy *Policy
	// version is the tag_classification_policies.version observed when the
	// entry was loaded. It documents why an upsert (which bumps version) must
	// invalidate the entry.
	version   int32
	fetchedAt time.Time
}

// PolicyCache is a short-TTL, workspace-keyed cache around
// Store.PolicyByWorkspace. Every cached entry carries the policy version; the
// policy upsert API calls Invalidate so the worker observes configuration
// changes without a hub restart. The TTL only covers cross-process writers.
type PolicyCache struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[uuid.UUID]policyCacheEntry
}

// NewPolicyCache applies safe defaults; a nil result is never returned.
func NewPolicyCache(cfg PolicyCacheConfig) *PolicyCache {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultPolicyCacheTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &PolicyCache{ttl: ttl, now: now, entries: make(map[uuid.UUID]policyCacheEntry)}
}

// Get returns the cached policy or loads it through load. The returned value is
// shared and must be treated as read-only.
func (c *PolicyCache) Get(
	ctx context.Context,
	workspaceID uuid.UUID,
	load func(context.Context, uuid.UUID) (*Policy, error),
) (*Policy, error) {
	if c == nil {
		return load(ctx, workspaceID)
	}
	now := c.now()
	c.mu.Lock()
	if entry, ok := c.entries[workspaceID]; ok && now.Sub(entry.fetchedAt) < c.ttl {
		c.mu.Unlock()
		return entry.policy, nil
	}
	c.mu.Unlock()

	policy, err := load(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.entries[workspaceID] = policyCacheEntry{
		policy:    policy,
		version:   policy.Version,
		fetchedAt: c.now(),
	}
	c.mu.Unlock()
	return policy, nil
}

// Invalidate drops the cached policy for workspaceID. It is called after a
// successful upsert so the next worker iteration reads the new version.
func (c *PolicyCache) Invalidate(workspaceID uuid.UUID) {
	if c == nil || workspaceID == uuid.Nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, workspaceID)
	c.mu.Unlock()
}
