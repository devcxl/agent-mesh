package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

type countingHeartbeatClient struct {
	calls atomic.Int64
}

func (c *countingHeartbeatClient) SessionHeartbeat(_ context.Context, _ *connect.Request[hubv1.SessionHeartbeatRequest]) (*connect.Response[hubv1.SessionHeartbeatResponse], error) {
	c.calls.Add(1)
	return connect.NewResponse(&hubv1.SessionHeartbeatResponse{}), nil
}

func waitForCount(t *testing.T, calls *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("heartbeat calls = %d, want at least %d", calls.Load(), want)
}

func TestSessionHeartbeatStopsAndRestartsWithoutLeaking(t *testing.T) {
	client := &countingHeartbeatClient{}
	hb := newSessionHeartbeat(client, "session-1", "owner-1", nil)
	hb.interval = 2 * time.Millisecond

	hb.Start(context.Background())
	waitForCount(t, &client.calls, 2)
	hb.Stop()

	stopped := client.calls.Load()
	time.Sleep(15 * time.Millisecond)
	if after := client.calls.Load(); after != stopped {
		t.Fatalf("heartbeat kept running after Stop: %d -> %d", stopped, after)
	}

	hb.Start(context.Background())
	waitForCount(t, &client.calls, stopped+1)
	hb.Stop()
}

func TestSessionHeartbeatStartIsIdempotent(t *testing.T) {
	client := &countingHeartbeatClient{}
	hb := newSessionHeartbeat(client, "session-1", "owner-1", nil)
	hb.interval = 2 * time.Millisecond

	hb.Start(context.Background())
	hb.Start(context.Background())
	hb.Start(context.Background())
	waitForCount(t, &client.calls, 1)
	hb.Stop()

	// If Start spawned duplicate goroutines, Stop would only join one and the
	// call count would keep increasing afterwards.
	stopped := client.calls.Load()
	time.Sleep(15 * time.Millisecond)
	if after := client.calls.Load(); after != stopped {
		t.Fatalf("duplicate heartbeat goroutines survived Stop: %d -> %d", stopped, after)
	}
}
