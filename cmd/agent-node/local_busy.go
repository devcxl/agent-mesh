package main

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// localWorktreeBlocklist records worktrees whose local flock is currently
// unavailable to this daemon (for example held by an external manual node or a
// just-failed lock attempt). Discovery excludes these worktree ids so a busy
// checkout cannot repeatedly win the poll and starve other worktrees.
type localWorktreeBlocklist struct {
	mu      sync.Mutex
	now     func() time.Time
	expires map[string]time.Time
}

func newLocalWorktreeBlocklist(now func() time.Time) *localWorktreeBlocklist {
	if now == nil {
		now = time.Now
	}
	return &localWorktreeBlocklist{now: now, expires: make(map[string]time.Time)}
}

func (b *localWorktreeBlocklist) Block(worktreeID string, ttl time.Duration) {
	if b == nil || strings.TrimSpace(worktreeID) == "" || ttl <= 0 {
		return
	}
	b.mu.Lock()
	b.expires[strings.TrimSpace(worktreeID)] = b.now().Add(ttl)
	b.mu.Unlock()
}

func (b *localWorktreeBlocklist) Unavailable() []string {
	if b == nil {
		return nil
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.expires))
	for id, until := range b.expires {
		if now.Before(until) {
			out = append(out, id)
		} else {
			delete(b.expires, id)
		}
	}
	sort.Strings(out)
	return out
}
