package app

import (
	"context"
	"time"
)

// superviseNode polls the local agent-node health and status until ctx ends.
// Phase 1 only reports state; auto-start of the node is a phase-2 feature (the
// desktop app must not launch a process it cannot sandbox itself).
func (a *App) superviseNode(ctx context.Context) {
	a.pollNode(ctx)
	ticker := time.NewTicker(a.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.pollNode(ctx)
		}
	}
}

func (a *App) pollNode(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	health, err := a.node.Health(ctx)
	if err != nil {
		a.nodeDown(err)
		return
	}
	if health.Status != "ok" {
		a.nodeDown(nil)
		return
	}
	status, err := a.node.Status(ctx)
	if err != nil {
		a.nodeDown(err)
		return
	}
	next := nodeStateFromStatus(status)
	next.CheckedAt = a.now()
	a.mu.Lock()
	prev := a.state.Node
	prev.CheckedAt = time.Time{}
	comparable := next
	comparable.CheckedAt = time.Time{}
	changed := prev != comparable
	lastErr := a.lastNodeErr
	if changed || lastErr != "" {
		a.state.Node = next
		a.lastNodeErr = ""
		a.state.UpdatedAt = a.now()
	}
	a.mu.Unlock()
	if changed || lastErr != "" {
		a.logger.Info("node healthy", "state", next.State, "protocol", next.Protocol)
		a.publish()
	}
}

func (a *App) nodeDown(err error) {
	msg := "node unreachable"
	if err != nil {
		msg = err.Error()
	}
	a.mu.Lock()
	already := !a.state.Node.Reachable && a.lastNodeErr == msg
	if !already {
		a.state.Node = NodeState{
			Reachable:   false,
			LastError:   msg,
			CheckedAt:   a.now(),
			State:       "offline",
			WGHandshake: "unknown",
		}
		a.lastNodeErr = msg
		a.state.UpdatedAt = a.now()
	}
	a.mu.Unlock()
	if !already {
		a.logger.Warn("node offline", "err", err)
		a.publish()
	}
}
