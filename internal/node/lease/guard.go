// Package lease provides process-unique lease ownership, local worktree locking,
// and a Hub-backed fenced worktree lease guard for agent-node.
//
// Hub exposes AcquireWorktreeLease / RenewWorktreeLease / ReleaseWorktreeLease.
// Release clears the Hub lease only when the holder session and fencing token
// match, so waking from an approval pause does not have to wait for TTL expiry.
package lease

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultLeaseSeconds            int32 = 60
	defaultExecutionTimeoutSeconds int32 = 300
	maxRenewInterval                     = 20 * time.Second
	maxOwnerIDLen                        = 128
)

var (
	// ErrLeaseHeld is returned when Acquire is called while this process already holds the lease.
	ErrLeaseHeld = errors.New("lease: worktree lease already held by this process")
	// ErrLeaseNotHeld is returned when renewing or inspecting a lease that is not held.
	ErrLeaseNotHeld = errors.New("lease: worktree lease is not held")
	// ErrLeaseLost is returned when the Hub reports the lease epoch is no longer ours.
	ErrLeaseLost = errors.New("lease: worktree lease lost")
	// ErrStaleFencingToken is returned when the Hub or local state reports a non-monotonic epoch.
	ErrStaleFencingToken = errors.New("lease: stale fencing token")
	// ErrAcquireRejected is returned when the Hub declines the lease acquisition.
	ErrAcquireRejected = errors.New("lease: acquire rejected")
)

// AcquireRequest is the node-side DTO mapped onto hub.v1.AcquireWorktreeLeaseRequest.
type AcquireRequest struct {
	WorktreeID             string
	SessionID              string
	ExpectedFencingToken   *int64
	LeaseSeconds           int32
	ExecutionTimeoutSecond int32
	LeaseOwnerID           string
	IdempotencyKey         string
}

// AcquireResult is the node-side DTO mapped from hub.v1.AcquireWorktreeLeaseResponse.
type AcquireResult struct {
	Acquired            bool
	FencingToken        int64
	LeaseExpiresAt      time.Time
	ExecutionDeadlineAt time.Time
	Reason              string
}

// RenewRequest is the node-side DTO mapped onto hub.v1.RenewWorktreeLeaseRequest.
type RenewRequest struct {
	WorktreeID             string
	SessionID              string
	FencingToken           int64
	LeaseSeconds           int32
	ExecutionTimeoutSecond *int32
	LeaseOwnerID           string
}

// RenewResult is the node-side DTO mapped from hub.v1.RenewWorktreeLeaseResponse.
type RenewResult struct {
	Renewed             bool
	FencingToken        int64
	LeaseExpiresAt      time.Time
	ExecutionDeadlineAt time.Time
	Reason              string
}

// ReleaseRequest is the node-side DTO mapped onto hub.v1.ReleaseWorktreeLeaseRequest.
type ReleaseRequest struct {
	WorktreeID     string
	SessionID      string
	FencingToken   int64
	IdempotencyKey string
}

// ReleaseResult is the node-side DTO mapped from hub.v1.ReleaseWorktreeLeaseResponse.
type ReleaseResult struct {
	Released        bool
	AlreadyReleased bool
	Reason          string
}

// HubClient is the narrow subset of HubControlService required by the lease guard.
type HubClient interface {
	AcquireWorktreeLease(ctx context.Context, req AcquireRequest) (AcquireResult, error)
	RenewWorktreeLease(ctx context.Context, req RenewRequest) (RenewResult, error)
	ReleaseWorktreeLease(ctx context.Context, req ReleaseRequest) (ReleaseResult, error)
}

// Metrics receives lease lifecycle signals. Implementations must be cheap and
// non-blocking; a nil Metrics disables recording.
type Metrics interface {
	RecordActiveLease(ctx context.Context, leaseKind string, active int64)
}

// Snapshot is a synchronized view of the live lease lifecycle for one guard.
// Consumers such as the local restore authorization check should read this
// instead of caching an initial token: approvals release and reacquire the
// lease mid-turn and advance the epoch.
type Snapshot struct {
	WorktreeID        string
	SessionID         string
	OwnerID           string
	Held              bool
	FencingToken      int64
	LeaseExpiresAt    time.Time
	ExecutionDeadline time.Time
}

// Config configures a Guard.
type Config struct {
	Client                  HubClient
	WorktreeID              string
	SessionID               string
	OwnerID                 string
	LeaseSeconds            int32
	ExecutionTimeoutSeconds int32
	RenewInterval           time.Duration
	Now                     func() time.Time
	OnError                 func(error)
	// OnLeaseLost is invoked once when the Hub definitively reports this process
	// no longer holds the lease (renew returned Renewed=false, expired epoch, or
	// a stale fencing token). Callers must use it to cancel the turn context so
	// the node stops executing work it no longer owns.
	OnLeaseLost func(error)
	// OnLeaseChange is invoked synchronously after every lease state
	// transition (acquire, release, reset, loss, renewed expiry). It runs
	// without holding the guard lock, so callbacks may call g.Snapshot().
	OnLeaseChange func(Snapshot)
	Metrics       Metrics
}

// Guard tracks a single worktree lease epoch for this process.
type Guard struct {
	cfg Config
	now func() time.Time

	mu                sync.Mutex
	held              bool
	fencingToken      int64
	leaseExpiresAt    time.Time
	executionDeadline time.Time
	lastRenew         time.Time
	lastErr           error
	heartbeatCancel   context.CancelFunc
	heartbeatDone     chan struct{}
	lostNotified      bool
}

// NewGuard validates cfg and constructs a Guard.
func NewGuard(cfg Config) (*Guard, error) {
	if cfg.Client == nil {
		return nil, errors.New("lease: hub client is required")
	}
	if strings.TrimSpace(cfg.WorktreeID) == "" {
		return nil, errors.New("lease: worktree_id is required")
	}
	if strings.TrimSpace(cfg.SessionID) == "" {
		return nil, errors.New("lease: session_id is required")
	}
	if cfg.OwnerID == "" {
		owner, err := NewOwnerID()
		if err != nil {
			return nil, err
		}
		cfg.OwnerID = owner
	}
	if len(cfg.OwnerID) > maxOwnerIDLen {
		return nil, fmt.Errorf("lease: lease_owner_id exceeds %d characters", maxOwnerIDLen)
	}
	if cfg.LeaseSeconds == 0 {
		cfg.LeaseSeconds = defaultLeaseSeconds
	}
	if cfg.LeaseSeconds < 1 || cfg.LeaseSeconds > 3600 {
		return nil, errors.New("lease: lease_seconds must be between 1 and 3600")
	}
	if cfg.ExecutionTimeoutSeconds == 0 {
		cfg.ExecutionTimeoutSeconds = defaultExecutionTimeoutSeconds
	}
	if cfg.ExecutionTimeoutSeconds < 30 || cfg.ExecutionTimeoutSeconds > 86400 {
		return nil, errors.New("lease: execution_timeout_seconds must be between 30 and 86400")
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = renewIntervalFor(cfg.LeaseSeconds)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Guard{cfg: cfg, now: now}, nil
}

// renewIntervalFor keeps the default heartbeat comfortably inside the lease TTL:
// min(20s, LeaseSeconds/3). A fixed 20s interval could equal or exceed a short
// LeaseSeconds configured by the operator, letting the lease expire between beats.
func renewIntervalFor(leaseSeconds int32) time.Duration {
	interval := time.Duration(leaseSeconds) * time.Second / 3
	if interval > maxRenewInterval {
		interval = maxRenewInterval
	}
	if interval <= 0 {
		interval = time.Second
	}
	return interval
}

// OwnerID returns the process-unique lease owner identifier.
func (g *Guard) OwnerID() string { return g.cfg.OwnerID }

// Snapshot returns a synchronized copy of the live lease state.
func (g *Guard) Snapshot() Snapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snapshotLocked()
}

func (g *Guard) snapshotLocked() Snapshot {
	return Snapshot{
		WorktreeID:        g.cfg.WorktreeID,
		SessionID:         g.cfg.SessionID,
		OwnerID:           g.cfg.OwnerID,
		Held:              g.held,
		FencingToken:      g.fencingToken,
		LeaseExpiresAt:    g.leaseExpiresAt,
		ExecutionDeadline: g.executionDeadline,
	}
}

func (g *Guard) notifyChange(snapshot Snapshot) {
	if g.cfg.OnLeaseChange != nil {
		g.cfg.OnLeaseChange(snapshot)
	}
}

// Held reports whether this process currently believes it holds the lease.
func (g *Guard) Held() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held
}

// FencingToken returns the last observed fencing token (0 before the first acquire).
func (g *Guard) FencingToken() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fencingToken
}

// LeaseExpiresAt returns the last Hub-reported lease expiry.
func (g *Guard) LeaseExpiresAt() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.leaseExpiresAt
}

// ExecutionDeadlineAt returns the last Hub-reported execution deadline.
func (g *Guard) ExecutionDeadlineAt() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.executionDeadline
}

// LastError returns the most recent heartbeat/renew error, if any.
func (g *Guard) LastError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastErr
}

// ExpectFencingToken primes the next Acquire with the fencing epoch that a
// restarted process learned from durable Hub state (the approval batch). The
// Hub still enforces that the session token matches this expected epoch, so the
// fenced Acquire remains the single atomic executor claim.
func (g *Guard) ExpectFencingToken(token int64) error {
	if token <= 0 {
		return fmt.Errorf("lease: expected fencing token must be positive, got %d", token)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return ErrLeaseHeld
	}
	if g.fencingToken != 0 && g.fencingToken != token {
		return fmt.Errorf("%w: local=%d expected=%d", ErrStaleFencingToken, g.fencingToken, token)
	}
	g.fencingToken = token
	return nil
}

// Acquire acquires a fresh lease epoch. It rejects a second acquire from the same
// process and never accepts a fencing token that does not advance the epoch.
func (g *Guard) Acquire(ctx context.Context) (int64, error) {
	g.mu.Lock()
	if g.held {
		tok := g.fencingToken
		g.mu.Unlock()
		return tok, ErrLeaseHeld
	}
	var expected *int64
	if g.fencingToken > 0 {
		tok := g.fencingToken
		expected = &tok
	}
	g.mu.Unlock()

	res, err := g.cfg.Client.AcquireWorktreeLease(ctx, AcquireRequest{
		WorktreeID:             g.cfg.WorktreeID,
		SessionID:              g.cfg.SessionID,
		ExpectedFencingToken:   expected,
		LeaseSeconds:           g.cfg.LeaseSeconds,
		ExecutionTimeoutSecond: g.cfg.ExecutionTimeoutSeconds,
		LeaseOwnerID:           g.cfg.OwnerID,
		IdempotencyKey:         acquireIdempotencyKey(g.cfg.WorktreeID),
	})
	if err != nil {
		return 0, fmt.Errorf("lease: acquire: %w", err)
	}
	if !res.Acquired {
		if strings.Contains(res.Reason, "stale_fencing_token") {
			return 0, fmt.Errorf("%w: %s", ErrStaleFencingToken, res.Reason)
		}
		return 0, fmt.Errorf("%w: %s", ErrAcquireRejected, res.Reason)
	}
	if res.FencingToken <= 0 {
		return 0, fmt.Errorf("lease: acquire returned non-positive fencing token %d", res.FencingToken)
	}

	// A heartbeat from a previous epoch may still be unwinding (for example
	// after a terminal renew failure). Join it before installing the new epoch
	// so StartHeartbeat below can never observe stale heartbeat state.
	g.StopHeartbeat()

	g.mu.Lock()
	if res.FencingToken <= g.fencingToken {
		g.mu.Unlock()
		return 0, fmt.Errorf("%w: current=%d received=%d", ErrStaleFencingToken, g.fencingToken, res.FencingToken)
	}
	g.held = true
	g.fencingToken = res.FencingToken
	g.leaseExpiresAt = res.LeaseExpiresAt
	g.executionDeadline = res.ExecutionDeadlineAt
	g.lastRenew = g.now()
	g.lastErr = nil
	g.lostNotified = false
	token := g.fencingToken
	snapshot := g.snapshotLocked()
	g.mu.Unlock()
	g.recordActive(ctx, 1)
	g.notifyChange(snapshot)
	// Reacquiring after an approval pause must restart the heartbeat; otherwise
	// the lease silently expires during the next long tool execution.
	g.StartHeartbeat(ctx)
	return token, nil
}

// Renew extends the current lease epoch. The Hub must echo the same fencing token.
func (g *Guard) Renew(ctx context.Context) (int64, error) {
	g.mu.Lock()
	if !g.held {
		g.mu.Unlock()
		return g.fencingToken, ErrLeaseNotHeld
	}
	token := g.fencingToken
	g.mu.Unlock()

	var timeoutPtr *int32
	if g.cfg.ExecutionTimeoutSeconds > 0 {
		timeout := g.cfg.ExecutionTimeoutSeconds
		timeoutPtr = &timeout
	}
	res, err := g.cfg.Client.RenewWorktreeLease(ctx, RenewRequest{
		WorktreeID:             g.cfg.WorktreeID,
		SessionID:              g.cfg.SessionID,
		FencingToken:           token,
		LeaseSeconds:           g.cfg.LeaseSeconds,
		ExecutionTimeoutSecond: timeoutPtr,
		LeaseOwnerID:           g.cfg.OwnerID,
	})
	if err != nil {
		g.recordError(err)
		// A transport failure must not keep us believing we own the worktree
		// past the Hub-reported lease expiry or execution deadline.
		if expiryErr := g.expireIfNeeded(ctx); expiryErr != nil {
			return token, expiryErr
		}
		return token, fmt.Errorf("lease: renew: %w", err)
	}
	if !res.Renewed {
		err = fmt.Errorf("%w: %s", ErrLeaseLost, res.Reason)
		g.loseLease(ctx, err)
		return token, err
	}
	if res.FencingToken != 0 && res.FencingToken != token {
		err = fmt.Errorf("%w: expected=%d received=%d", ErrStaleFencingToken, token, res.FencingToken)
		g.loseLease(ctx, err)
		return token, err
	}

	g.mu.Lock()
	var (
		snapshot Snapshot
		changed  bool
	)
	if g.fencingToken == token {
		g.leaseExpiresAt = res.LeaseExpiresAt
		g.executionDeadline = res.ExecutionDeadlineAt
		g.lastRenew = g.now()
		g.lastErr = nil
		snapshot = g.snapshotLocked()
		changed = true
	}
	g.mu.Unlock()
	if changed {
		g.notifyChange(snapshot)
	}
	g.recordActive(ctx, 1)
	// Defensive: never report a renewed lease that is already past its local
	// expiry/deadline (for example a skewed or stale Hub response).
	if expiryErr := g.expireIfNeeded(ctx); expiryErr != nil {
		return token, expiryErr
	}
	return token, nil
}

// Release stops heartbeats, drops the local held state, and asks the Hub to
// clear the lease. The fencing token is intentionally retained locally so the
// next Acquire advances the Hub epoch rather than starting a new one.
func (g *Guard) Release(ctx context.Context) error {
	g.StopHeartbeat()
	g.mu.Lock()
	wasHeld := g.held
	token := g.fencingToken
	worktreeID := g.cfg.WorktreeID
	sessionID := g.cfg.SessionID
	g.held = false
	g.leaseExpiresAt = time.Time{}
	g.executionDeadline = time.Time{}
	snapshot := g.snapshotLocked()
	g.mu.Unlock()

	if wasHeld {
		g.recordActive(ctx, 0)
		g.notifyChange(snapshot)
	}
	if !wasHeld || g.cfg.Client == nil {
		return nil
	}

	callCtx := ctx
	if _, ok := callCtx.Deadline(); !ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, 10*time.Second)
		defer cancel()
	}
	res, err := g.cfg.Client.ReleaseWorktreeLease(callCtx, ReleaseRequest{
		WorktreeID:     worktreeID,
		SessionID:      sessionID,
		FencingToken:   token,
		IdempotencyKey: "release-" + worktreeID + "-" + strconv.FormatInt(token, 10),
	})
	if err != nil {
		return err
	}
	// A rejected release means this process was not the holder anymore; surface it
	// instead of silently pretending the lease was cleared.
	if !res.Released && !res.AlreadyReleased {
		return fmt.Errorf("lease: release rejected: %s", res.Reason)
	}
	return nil
}

// ResetForNextTurn drops the local epoch bookkeeping after the Hub has retired
// the current epoch (SessionTurnEnd). The process keeps its identity and local
// worktree flock; only the epoch is forgotten. The next Acquire must start from
// an unset expected_fencing_token because a waiting_input session has no live
// execution_fencing_token and the Hub rejects a stale expected token.
func (g *Guard) ResetForNextTurn() {
	g.StopHeartbeat()
	g.mu.Lock()
	g.held = false
	g.fencingToken = 0
	g.leaseExpiresAt = time.Time{}
	g.executionDeadline = time.Time{}
	g.lastRenew = time.Time{}
	g.lastErr = nil
	g.lostNotified = false
	snapshot := g.snapshotLocked()
	g.mu.Unlock()
	g.notifyChange(snapshot)
}

// StartHeartbeat renews the lease every RenewInterval until ctx is cancelled or
// the lease is released. Renew errors are surfaced through Config.OnError.
func (g *Guard) StartHeartbeat(ctx context.Context) {
	for {
		g.mu.Lock()
		if g.heartbeatCancel == nil {
			hbCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			g.heartbeatCancel = cancel
			g.heartbeatDone = done
			g.mu.Unlock()
			go g.runHeartbeat(hbCtx, cancel, done)
			return
		}
		done := g.heartbeatDone
		g.mu.Unlock()
		// If a prior loop has already exited but has not cleared its state
		// yet, wait for it and take ownership of a fresh heartbeat loop.
		if done == nil {
			return
		}
		select {
		case <-done:
			continue
		default:
			return
		}
	}
}

func (g *Guard) runHeartbeat(hbCtx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer func() {
		cancel()
		g.mu.Lock()
		if g.heartbeatDone == done {
			g.heartbeatCancel = nil
			g.heartbeatDone = nil
		}
		g.mu.Unlock()
		close(done)
	}()

	ticker := time.NewTicker(g.cfg.RenewInterval)
	defer ticker.Stop()
	expiryTimer := time.NewTimer(g.timeUntilLeaseExpiry())
	defer expiryTimer.Stop()
	for {
		select {
		case <-hbCtx.Done():
			return
		case <-expiryTimer.C:
			if !g.Held() {
				return
			}
			if expiryErr := g.expireIfNeeded(hbCtx); expiryErr != nil {
				if g.cfg.OnError != nil {
					g.cfg.OnError(expiryErr)
				}
				return
			}
			resetTimer(expiryTimer, g.timeUntilLeaseExpiry())
		case <-ticker.C:
			if !g.Held() {
				return
			}
			renewCtx, renewCancel := context.WithTimeout(hbCtx, g.cfg.RenewInterval)
			_, err := g.Renew(renewCtx)
			renewCancel()
			if err != nil && g.cfg.OnError != nil {
				g.cfg.OnError(err)
			}
			if !g.Held() {
				// Renew reported a terminal loss; stop renewing a lease we no
				// longer own.
				return
			}
			if expiryErr := g.expireIfNeeded(hbCtx); expiryErr != nil {
				if g.cfg.OnError != nil {
					g.cfg.OnError(expiryErr)
				}
				return
			}
			resetTimer(expiryTimer, g.timeUntilLeaseExpiry())
		}
	}
}

func resetTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

// timeUntilLeaseExpiry returns the duration until the earlier of the local
// lease expiry and execution deadline. Zero or negative durations fire the
// watchdog immediately.
func (g *Guard) timeUntilLeaseExpiry() time.Duration {
	g.mu.Lock()
	leaseExpiresAt := g.leaseExpiresAt
	executionDeadline := g.executionDeadline
	g.mu.Unlock()
	var earliest time.Time
	if !leaseExpiresAt.IsZero() {
		earliest = leaseExpiresAt
	}
	if !executionDeadline.IsZero() && (earliest.IsZero() || executionDeadline.Before(earliest)) {
		earliest = executionDeadline
	}
	if earliest.IsZero() {
		return time.Hour
	}
	d := earliest.Sub(g.now())
	if d <= 0 {
		return 0
	}
	return d
}

// localExpiryCause returns ErrLeaseLost when now has reached either the
// Hub-reported lease expiry or the execution deadline.
func localExpiryCause(now time.Time, leaseExpiresAt, executionDeadline time.Time) error {
	if !leaseExpiresAt.IsZero() && !now.Before(leaseExpiresAt) {
		return fmt.Errorf("%w: local lease expired at %s", ErrLeaseLost, leaseExpiresAt.UTC().Format(time.RFC3339))
	}
	if !executionDeadline.IsZero() && !now.Before(executionDeadline) {
		return fmt.Errorf("%w: execution deadline reached at %s", ErrLeaseLost, executionDeadline.UTC().Format(time.RFC3339))
	}
	return nil
}

// StopHeartbeat stops the background renew loop and waits for it to exit.
func (g *Guard) StopHeartbeat() {
	g.mu.Lock()
	cancel := g.heartbeatCancel
	done := g.heartbeatDone
	g.heartbeatCancel = nil
	g.heartbeatDone = nil
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// loseLease records a definitive lease loss: the local held flag is cleared and
// OnLeaseLost is invoked exactly once per epoch so the caller can cancel the turn
// context. It never blocks on the callback while holding the guard lock.
func (g *Guard) loseLease(ctx context.Context, cause error) {
	g.mu.Lock()
	if !g.held {
		g.mu.Unlock()
		return
	}
	cb, notify, snapshot := g.markLostLocked(cause)
	g.mu.Unlock()

	g.emitLoss(ctx, cb, notify, snapshot, cause)
}

// expireIfNeeded clears local lease ownership once the Hub-reported lease
// expiry or execution deadline has passed. It is safe to call even when the
// Hub cannot be reached; returns the loss cause when it expired the lease.
func (g *Guard) expireIfNeeded(ctx context.Context) error {
	g.mu.Lock()
	if !g.held {
		g.mu.Unlock()
		return nil
	}
	cause := localExpiryCause(g.now(), g.leaseExpiresAt, g.executionDeadline)
	if cause == nil {
		g.mu.Unlock()
		return nil
	}
	cb, notify, snapshot := g.markLostLocked(cause)
	g.mu.Unlock()

	g.emitLoss(ctx, cb, notify, snapshot, cause)
	return cause
}

func (g *Guard) markLostLocked(cause error) (func(error), bool, Snapshot) {
	g.held = false
	g.leaseExpiresAt = time.Time{}
	g.executionDeadline = time.Time{}
	g.lastErr = cause
	notify := !g.lostNotified
	g.lostNotified = true
	cb := g.cfg.OnLeaseLost
	snapshot := g.snapshotLocked()
	return cb, notify, snapshot
}

func (g *Guard) emitLoss(ctx context.Context, cb func(error), notify bool, snapshot Snapshot, cause error) {
	g.recordActive(ctx, 0)
	g.notifyChange(snapshot)
	if notify && cb != nil {
		cb(cause)
	}
}

// acquireIdempotencyKey gives each Acquire call a unique, replay-safe key so the
// Hub does not deduplicate a fresh epoch against an earlier acquisition.
func acquireIdempotencyKey(worktreeID string) string {
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	return "acquire-" + worktreeID + "-" + hex.EncodeToString(nonce[:])
}

func (g *Guard) recordError(err error) {
	g.mu.Lock()
	g.lastErr = err
	g.mu.Unlock()
}

func (g *Guard) recordActive(ctx context.Context, active int64) {
	if g.cfg.Metrics == nil {
		return
	}
	g.cfg.Metrics.RecordActiveLease(ctx, "worktree", active)
}

// NewOwnerID returns a process-unique lease owner id of the form
// "<hostname>-<pid>-<8 random bytes hex>". It is stable for the process lifetime.
func NewOwnerID() (string, error) {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "node"
	}
	host = sanitizeOwnerPart(host)
	var randBytes [8]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return "", fmt.Errorf("lease: generate owner nonce: %w", err)
	}
	id := fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(randBytes[:]))
	if len(id) > maxOwnerIDLen {
		id = id[:maxOwnerIDLen]
	}
	return id, nil
}

func sanitizeOwnerPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if out == "" {
		return "node"
	}
	return out
}
