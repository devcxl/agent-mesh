package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

const sessionHeartbeatInterval = 30 * time.Second

// sessionHeartbeatClient is the narrow Hub surface the heartbeat needs. The
// generated connect client satisfies it; tests use a fake.
type sessionHeartbeatClient interface {
	SessionHeartbeat(ctx context.Context, req *connect.Request[hubv1.SessionHeartbeatRequest]) (*connect.Response[hubv1.SessionHeartbeatResponse], error)
}

// sessionHeartbeat periodically reports that the node still owns the session.
// It can be stopped for an idle waiting_input period and started again after the
// next lease acquire. Start and Stop are idempotent and Stop joins the
// goroutine, so a follow-mode process does not leak one heartbeat per turn.
type sessionHeartbeat struct {
	client    sessionHeartbeatClient
	sessionID string
	ownerID   string
	logger    *slog.Logger
	interval  time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func newSessionHeartbeat(client sessionHeartbeatClient, sessionID, ownerID string, logger *slog.Logger) *sessionHeartbeat {
	return &sessionHeartbeat{
		client:    client,
		sessionID: sessionID,
		ownerID:   ownerID,
		logger:    logger,
		interval:  sessionHeartbeatInterval,
	}
}

// Start begins heartbeating. It is a no-op when a heartbeat is already running.
func (h *sessionHeartbeat) Start(ctx context.Context) {
	h.mu.Lock()
	if h.cancel != nil {
		h.mu.Unlock()
		return
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	h.cancel = cancel
	h.done = done
	interval := h.interval
	h.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				callCtx, callCancel := context.WithTimeout(hbCtx, 10*time.Second)
				_, err := h.client.SessionHeartbeat(callCtx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
					SessionId:    h.sessionID,
					LeaseOwnerId: h.ownerID,
				}))
				callCancel()
				if err != nil && h.logger != nil {
					h.logger.Warn("session heartbeat failed", "err", err)
				}
			}
		}
	}()
}

// Stop cancels the heartbeat and waits for its goroutine to exit.
func (h *sessionHeartbeat) Stop() {
	h.mu.Lock()
	cancel := h.cancel
	done := h.done
	h.cancel = nil
	h.done = nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
