package tagging

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPolicyCacheTTLAndInvalidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := NewPolicyCache(PolicyCacheConfig{
		TTL: 5 * time.Second,
		Now: func() time.Time { return now },
	})
	ws := uuid.New()
	var loads atomic.Int64
	load := func(context.Context, uuid.UUID) (*Policy, error) {
		version := int32(loads.Add(1))
		return &Policy{ID: uuid.New(), WorkspaceID: ws, Version: version}, nil
	}

	first, err := cache.Get(context.Background(), ws, load)
	if err != nil || first.Version != 1 {
		t.Fatalf("first load: %+v %v", first, err)
	}
	cached, err := cache.Get(context.Background(), ws, load)
	if err != nil || cached.Version != 1 || loads.Load() != 1 {
		t.Fatalf("expected cached v1, got %+v loads=%d err=%v", cached, loads.Load(), err)
	}

	// TTL expiry refreshes.
	now = now.Add(6 * time.Second)
	refreshed, err := cache.Get(context.Background(), ws, load)
	if err != nil || refreshed.Version != 2 || loads.Load() != 2 {
		t.Fatalf("expected refresh v2, got %+v loads=%d err=%v", refreshed, loads.Load(), err)
	}

	// Explicit invalidation (policy upsert) refreshes immediately.
	cache.Invalidate(ws)
	invalidated, err := cache.Get(context.Background(), ws, load)
	if err != nil || invalidated.Version != 3 || loads.Load() != 3 {
		t.Fatalf("expected invalidated v3, got %+v loads=%d err=%v", invalidated, loads.Load(), err)
	}
}
