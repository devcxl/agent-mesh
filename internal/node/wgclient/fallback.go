package wgclient

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Plane identifies the active control-plane transport between an agent node and the Hub.
type Plane string

const (
	// PlaneDirectWG is the default control plane: WireGuard (443/UDP) + internal RPC at 10.66.0.1:7443.
	PlaneDirectWG Plane = "direct_wg"
	// PlaneFallbackWSS is the weak-network fallback: a 443/TCP WebSocket-style tunnel to the Hub
	// public plane, used when UDP is dropped by DPI or a firewall.
	PlaneFallbackWSS Plane = "fallback_wss"
)

const (
	// DefaultHandshakeTimeout is how old the most recent WireGuard handshake may be before the
	// dataplane is considered dead.
	DefaultHandshakeTimeout = 30 * time.Second
	// DefaultProbeTimeout bounds a single liveness probe (command or HTTP request).
	DefaultProbeTimeout = 5 * time.Second
	// DefaultEvaluateInterval is the direct-plane health sampling period.
	DefaultEvaluateInterval = 5 * time.Second
	// DefaultFailoverThreshold is the number of consecutive unhealthy samples before failing over.
	DefaultFailoverThreshold = 2
	// DefaultRecoveryThreshold is the number of consecutive healthy probes before returning to WG.
	DefaultRecoveryThreshold = 3
	// DefaultRecoveryProbeInterval is the first UDP recovery probe delay while in fallback.
	DefaultRecoveryProbeInterval = 30 * time.Second
	// DefaultMinDwellTime is the hysteresis floor: a plane must stay active for this long before
	// a health-driven transition is evaluated again.
	DefaultMinDwellTime = 15 * time.Second
	// DefaultMaxProbeBackoff caps the exponential UDP recovery probe backoff.
	DefaultMaxProbeBackoff = 5 * time.Minute
)

var (
	// ErrFailoverClosed is returned when the controller is used after Close.
	ErrFailoverClosed = errors.New("wgclient: failover controller closed")
	// ErrInvalidFallbackConfig is returned for unusable FallbackConfig values.
	ErrInvalidFallbackConfig = errors.New("wgclient: invalid fallback configuration")
)

// HandshakeProbe reports the timestamp of the most recent successful WireGuard handshake.
// A zero timestamp means "never handshaked". Implementations must be safe for concurrent use
// and should honour ctx cancellation.
type HandshakeProbe interface {
	LastHandshake(ctx context.Context) (time.Time, error)
}

// HandshakeTrigger is an optional capability of a HandshakeProbe that can actively poke the
// WireGuard dataplane (for example by touching persistent-keepalive) before a recovery probe.
type HandshakeTrigger interface {
	TriggerHandshake(ctx context.Context) error
}

// StateChange describes an observed control-plane transition. It is delivered to
// FallbackConfig.OnStateChange outside of the controller lock; handlers must not block.
type StateChange struct {
	From     Plane
	To       Plane
	Reason   string
	At       time.Time
	Failures int
}

// FallbackStats is a point-in-time snapshot for observability.
type FallbackStats struct {
	Plane             Plane
	Since             time.Time
	Failures          int
	Recoveries        int
	Transitions       int
	LastChangeAt      time.Time
	LastProbeAt       time.Time
	LastProbeHealthy  bool
	LastProbeErr      string
	NextRecoveryProbe time.Time
}

// FallbackConfig configures the direct WireGuard ↔ 443/TCP WSS fallback state machine.
type FallbackConfig struct {
	// Probe observes WireGuard handshake liveness. Required.
	Probe HandshakeProbe
	// HandshakeTimeout is the maximum acceptable age of the latest handshake.
	HandshakeTimeout time.Duration
	// ProbeTimeout bounds a single probe invocation.
	ProbeTimeout time.Duration
	// EvaluateInterval is the direct-plane health sampling period.
	EvaluateInterval time.Duration
	// FailoverThreshold is the number of consecutive unhealthy samples before switching to WSS.
	FailoverThreshold int
	// RecoveryThreshold is the number of consecutive healthy probes before switching back to WG.
	RecoveryThreshold int
	// RecoveryProbeInterval is the initial UDP recovery probe delay while in fallback.
	RecoveryProbeInterval time.Duration
	// MinDwellTime is the minimum time a plane stays active before health-driven transitions.
	MinDwellTime time.Duration
	// MaxProbeBackoff caps the exponential recovery probe backoff.
	MaxProbeBackoff time.Duration
	// OnStateChange is invoked after each successful transition. It must be non-blocking.
	OnStateChange func(StateChange)
	// Clock is injectable for deterministic tests. Defaults to time.Now.
	Clock func() time.Time
	// Outbox persists idempotent control-plane requests across plane switches.
	// Defaults to a bounded in-memory outbox.
	Outbox Outbox
	// MaxPending is the in-memory outbox capacity when Outbox is nil.
	MaxPending int
}

func (c FallbackConfig) withDefaults() FallbackConfig {
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = DefaultProbeTimeout
	}
	if c.EvaluateInterval <= 0 {
		c.EvaluateInterval = DefaultEvaluateInterval
	}
	if c.FailoverThreshold <= 0 {
		c.FailoverThreshold = DefaultFailoverThreshold
	}
	if c.RecoveryThreshold <= 0 {
		c.RecoveryThreshold = DefaultRecoveryThreshold
	}
	if c.RecoveryProbeInterval <= 0 {
		c.RecoveryProbeInterval = DefaultRecoveryProbeInterval
	}
	if c.MinDwellTime < 0 {
		c.MinDwellTime = 0
	}
	if c.MaxProbeBackoff <= 0 {
		c.MaxProbeBackoff = DefaultMaxProbeBackoff
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.MaxPending <= 0 {
		c.MaxPending = 1024
	}
	return c
}

// FallbackController owns the direct_wg ↔ fallback_wss state machine. All methods are safe for
// concurrent use.
type FallbackController struct {
	cfg    FallbackConfig
	outbox Outbox

	mu           sync.Mutex
	plane        Plane
	since        time.Time
	failures     int
	recoveries   int
	transitions  int
	lastChangeAt time.Time
	lastProbeAt  time.Time
	lastProbeOK  bool
	lastProbeErr error
	nextProbeAt  time.Time
	probeBackoff time.Duration
	closed       bool
	running      bool
	cancel       context.CancelFunc

	wg sync.WaitGroup
}

// NewFallbackController validates cfg and starts in PlaneDirectWG.
func NewFallbackController(cfg FallbackConfig) (*FallbackController, error) {
	if cfg.Probe == nil {
		return nil, fmt.Errorf("%w: Probe is required", ErrInvalidFallbackConfig)
	}
	cfg = cfg.withDefaults()
	outbox := cfg.Outbox
	if outbox == nil {
		outbox = NewMemoryOutbox(cfg.MaxPending, cfg.Clock)
	}
	now := cfg.Clock()
	return &FallbackController{
		cfg:    cfg,
		outbox: outbox,
		plane:  PlaneDirectWG,
		since:  now,
	}, nil
}

// Plane returns the currently selected control-plane transport.
func (c *FallbackController) Plane() Plane {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.plane
}

// Stats returns a consistent observability snapshot.
func (c *FallbackController) Stats() FallbackStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := FallbackStats{
		Plane:             c.plane,
		Since:             c.since,
		Failures:          c.failures,
		Recoveries:        c.recoveries,
		Transitions:       c.transitions,
		LastChangeAt:      c.lastChangeAt,
		LastProbeAt:       c.lastProbeAt,
		LastProbeHealthy:  c.lastProbeOK,
		NextRecoveryProbe: c.nextProbeAt,
	}
	if c.lastProbeErr != nil {
		s.LastProbeErr = c.lastProbeErr.Error()
	}
	return s
}

// Evaluate performs one health sample and applies the hysteresis rules. It is exported so
// operators and tests can drive the machine deterministically without Start's ticker.
func (c *FallbackController) Evaluate(ctx context.Context) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	plane := c.plane
	if plane == PlaneFallbackWSS && c.cfg.Clock().Before(c.nextProbeAt) {
		c.mu.Unlock()
		return
	}
	trigger, _ := c.cfg.Probe.(HandshakeTrigger)
	c.mu.Unlock()

	if trigger != nil {
		triggerCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeTimeout)
		_ = trigger.TriggerHandshake(triggerCtx)
		cancel()
	}
	healthy, probeErr := c.probe(ctx)

	c.mu.Lock()
	if c.closed || c.plane != plane {
		c.mu.Unlock()
		return
	}
	now := c.cfg.Clock()
	c.lastProbeAt = now
	c.lastProbeOK = healthy
	c.lastProbeErr = probeErr

	var change *StateChange
	if plane == PlaneDirectWG {
		if healthy {
			c.failures = 0
			c.mu.Unlock()
			return
		}
		c.failures++
		if c.failures >= c.cfg.FailoverThreshold && c.dwellSatisfiedLocked(now) {
			change = c.transitionLocked(PlaneFallbackWSS, c.failoverReasonLocked(probeErr))
		}
	} else {
		if healthy {
			c.recoveries++
			if c.recoveries >= c.cfg.RecoveryThreshold && c.dwellSatisfiedLocked(now) {
				change = c.transitionLocked(PlaneDirectWG, "wireguard handshake restored")
			}
		} else {
			c.recoveries = 0
			c.probeBackoff = nextBackoff(c.probeBackoff, c.cfg.RecoveryProbeInterval, c.cfg.MaxProbeBackoff)
			c.nextProbeAt = now.Add(c.probeBackoff)
		}
	}
	c.mu.Unlock()
	c.notify(change)
}

// ReportTransportError feeds a control-plane transport error observed over the direct plane
// into the state machine. Transport errors are hard evidence, so they bypass MinDwellTime.
func (c *FallbackController) ReportTransportError(err error) {
	if err == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.plane != PlaneDirectWG {
		c.mu.Unlock()
		return
	}
	c.failures++
	var change *StateChange
	if c.failures >= c.cfg.FailoverThreshold {
		change = c.transitionLocked(PlaneFallbackWSS, "control-plane transport error: "+err.Error())
	}
	c.mu.Unlock()
	c.notify(change)
}

// Override forces a plane for operational recovery or tests. It bypasses health hysteresis
// but still resets probe bookkeeping.
func (c *FallbackController) Override(plane Plane, reason string) error {
	switch plane {
	case PlaneDirectWG, PlaneFallbackWSS:
	default:
		return fmt.Errorf("%w: unknown plane %q", ErrInvalidFallbackConfig, plane)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrFailoverClosed
	}
	change := c.transitionLocked(plane, reason)
	c.mu.Unlock()
	c.notify(change)
	return nil
}

// Start launches the background health loop until ctx is cancelled or Close is called.
func (c *FallbackController) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrFailoverClosed
	}
	if c.running {
		c.mu.Unlock()
		return nil
	}
	loopCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.running = true
	c.mu.Unlock()

	c.wg.Add(1)
	go c.loop(loopCtx)
	return nil
}

func (c *FallbackController) loop(ctx context.Context) {
	defer c.wg.Done()
	for {
		c.Evaluate(ctx)
		timer := time.NewTimer(c.nextDelay())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *FallbackController) nextDelay() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	delay := c.cfg.EvaluateInterval
	if c.plane == PlaneFallbackWSS {
		if d := c.nextProbeAt.Sub(c.cfg.Clock()); d > delay {
			delay = d
		}
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	return delay
}

// Close stops the health loop. It is idempotent.
func (c *FallbackController) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.running = false
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	return nil
}

func (c *FallbackController) probe(ctx context.Context) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeTimeout)
	defer cancel()
	last, err := c.cfg.Probe.LastHandshake(probeCtx)
	if err != nil {
		return false, err
	}
	if last.IsZero() {
		return false, errors.New("no wireguard handshake observed")
	}
	age := c.cfg.Clock().Sub(last)
	if age < 0 {
		age = 0
	}
	if age > c.cfg.HandshakeTimeout {
		return false, fmt.Errorf("wireguard handshake stale by %s", age.Round(time.Second))
	}
	return true, nil
}

func (c *FallbackController) dwellSatisfiedLocked(now time.Time) bool {
	if c.cfg.MinDwellTime <= 0 {
		return true
	}
	return now.Sub(c.since) >= c.cfg.MinDwellTime
}

func (c *FallbackController) failoverReasonLocked(probeErr error) string {
	if probeErr != nil {
		return "wireguard handshake timeout: " + probeErr.Error()
	}
	return "wireguard handshake timeout"
}

func (c *FallbackController) transitionLocked(to Plane, reason string) *StateChange {
	if c.plane == to {
		return nil
	}
	now := c.cfg.Clock()
	change := &StateChange{
		From:     c.plane,
		To:       to,
		Reason:   reason,
		At:       now,
		Failures: c.failures,
	}
	c.plane = to
	c.since = now
	c.transitions++
	c.lastChangeAt = now
	c.failures = 0
	c.recoveries = 0
	c.probeBackoff = 0
	c.nextProbeAt = time.Time{}
	if to == PlaneFallbackWSS {
		c.probeBackoff = c.cfg.RecoveryProbeInterval
		c.nextProbeAt = now.Add(c.cfg.RecoveryProbeInterval)
	}
	return change
}

func (c *FallbackController) notify(change *StateChange) {
	if change == nil || c.cfg.OnStateChange == nil {
		return
	}
	c.cfg.OnStateChange(*change)
}

func nextBackoff(current, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = DefaultRecoveryProbeInterval
	}
	if max <= 0 {
		max = DefaultMaxProbeBackoff
	}
	switch {
	case current <= 0:
		return base
	case current >= max:
		return max
	}
	doubled := current * 2
	if doubled > max || doubled <= 0 {
		return max
	}
	return doubled
}
