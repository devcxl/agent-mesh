package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeStreams struct {
	mu       sync.Mutex
	handlers *hubclient.SessionEventHandlers
	lastID   string
	calls    int
}

func (f *fakeStreams) StreamBoard(ctx context.Context, _ string, _ string, _ hubclient.StreamConfig, _ hubclient.BoardHandlers) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeStreams) StreamSession(context.Context, string, string, hubclient.StreamConfig, hubclient.SessionHandlers) error {
	return nil
}

func (f *fakeStreams) StreamSessionEvents(ctx context.Context, _ string, lastEventID string, _ hubclient.StreamConfig, h hubclient.SessionEventHandlers) error {
	f.mu.Lock()
	f.handlers = &h
	f.lastID = lastEventID
	f.calls++
	f.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeStreams) emit(ev hubclient.SessionEvent) bool {
	f.mu.Lock()
	h := f.handlers
	f.mu.Unlock()
	if h == nil || h.OnEvent == nil {
		return false
	}
	h.OnEvent(ev)
	return true
}

func (f *fakeStreams) cursor(id string) bool {
	f.mu.Lock()
	h := f.handlers
	f.mu.Unlock()
	if h == nil || h.OnCursor == nil {
		return false
	}
	h.OnCursor(id)
	return true
}

func (f *fakeStreams) handlerReady() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handlers != nil
}

func (f *fakeStreams) lastCursor() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastID
}

type fakeCheckpoints struct {
	mu    sync.Mutex
	calls int
	req   hubclient.RestoreCheckpointResult
	args  struct {
		workspace, session, checkpoint string
		fencing                        int64
		safety                         bool
		key                            string
	}
	err error
}

func (f *fakeCheckpoints) RestoreCheckpoint(_ context.Context, workspaceID, sessionID, checkpointID string, fencingToken int64, safety bool, key string) (hubclient.RestoreCheckpointResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.args.workspace, f.args.session, f.args.checkpoint = workspaceID, sessionID, checkpointID
	f.args.fencing, f.args.safety, f.args.key = fencingToken, safety, key
	if f.err != nil {
		return hubclient.RestoreCheckpointResult{}, f.err
	}
	return f.req, nil
}

func (f *fakeCheckpoints) snapshot() (int, int64, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.args.fencing, f.args.checkpoint
}

func newSessionApp(streams *fakeStreams) *App {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	a := New(Options{
		Auth:      auth,
		Board:     &fakeBoard{},
		Approvals: &fakeApprovals{},
		Streams:   streams,
		Cache:     newFakeCache(),
		Now:       func() time.Time { return time.Unix(1000, 0) },
	})
	a.Start(context.Background())
	return a
}

func TestFocusSessionStreamsSnapshotAndDelta(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)

	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventSnapshot,
		EventID: "1:snap",
		Snapshot: &hubclient.SessionSnapshot{
			SessionID: "s1", WorkspaceID: "ws-1", Status: "SESSION_STATUS_ACTIVE",
			Messages: []hubclient.SessionMessage{{
				ID: "m1", Role: "MESSAGE_ROLE_ASSISTANT", Status: "MESSAGE_STATUS_STREAMING",
				Blocks: []hubclient.SessionBlock{{ID: "b1", SeqIndex: 0, BlockType: "text", Content: "hello"}},
			}},
		},
	})
	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventBlockDelta,
		EventID: "2:d1",
		Delta: &hubclient.SessionBlockDelta{
			MessageID: "m1", SeqIndex: 0, BlockType: "text", Delta: " world",
		},
	})
	streams.cursor("2:d1")

	waitFor(t, "block applied", func() bool {
		st := a.State()
		return len(st.Session.Blocks) == 1 && st.Session.Blocks[0].Content == "hello world"
	})
	st := a.State()
	if st.Tab != TabSessions || st.Session.Source != SourceLive {
		t.Fatalf("session state = %+v", st.Session)
	}
	if !st.Session.Streaming || st.Session.LastEventID != "2:d1" {
		t.Fatalf("streaming/cursor = %+v", st.Session)
	}
	if st.Session.SessionID != "s1" || st.Session.HeadMessageID != "" {
		t.Fatalf("ids = %+v", st.Session)
	}
}

func TestFollowEndToggle(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	if !a.State().Session.FollowEnd {
		t.Fatal("follow-end should start on")
	}
	a.SetFollowEnd(false)
	if a.State().Session.FollowEnd {
		t.Fatal("follow-end should pause")
	}
	a.ScrollSessionToEnd()
	if !a.State().Session.FollowEnd {
		t.Fatal("scroll to end should resume follow")
	}
}

func TestSessionDisconnectMarksReconnecting(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)
	streams.mu.Lock()
	h := streams.handlers
	streams.mu.Unlock()
	if h == nil || h.OnError == nil {
		t.Fatal("handler missing")
	}
	h.OnError(errors.New("connection reset"))
	waitFor(t, "reconnect state", func() bool {
		st := a.State()
		return st.Session.Reconnecting && st.Session.RetryAttempts == 1
	})
}

func TestCheckpointRestoreNeedsDoubleConfirmation(t *testing.T) {
	streams := &fakeStreams{}
	checkpoints := &fakeCheckpoints{req: hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}}
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:       &fakeBoard{},
		Approvals:   &fakeApprovals{},
		Streams:     streams,
		Checkpoints: checkpoints,
		Cache:       newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.update(func(s *State) { s.Node.FencingToken = 7 })
	a.FocusSession("s1")

	a.RequestRestoreCheckpoint("cp-1")
	if a.State().Session.Restore == nil {
		t.Fatal("restore dialog missing")
	}
	a.ConfirmRestoreCheckpoint()
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatal("first confirmation must not restore")
	}
	if step := a.State().Session.Restore; step == nil || step.Step != RestoreStepConfirm {
		t.Fatalf("step = %+v", step)
	}
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "restore call", func() bool {
		calls, _, _ := checkpoints.snapshot()
		return calls == 1
	})
	calls, fencing, checkpoint := checkpoints.snapshot()
	if calls != 1 || fencing != 7 || checkpoint != "cp-1" {
		t.Fatalf("restore args calls=%d fencing=%d checkpoint=%q", calls, fencing, checkpoint)
	}
	checkpoints.mu.Lock()
	safety := checkpoints.args.safety
	key := checkpoints.args.key
	checkpoints.mu.Unlock()
	if !safety || key == "" {
		t.Fatalf("safety=%v key=%q", safety, key)
	}
	waitFor(t, "banner", func() bool { return a.State().Banner != "" })
	if a.State().Session.HeadMessageID != "m-restored" {
		t.Fatalf("head = %q", a.State().Session.HeadMessageID)
	}
}

func TestCheckpointRestoreRejectsWhenOffline(t *testing.T) {
	streams := &fakeStreams{}
	checkpoints := &fakeCheckpoints{}
	a := New(Options{
		Auth: &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}, Board: &fakeBoard{},
		Approvals: &fakeApprovals{}, Streams: streams, Checkpoints: checkpoints, Cache: newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.update(func(s *State) { s.Offline = true })
	a.RequestRestoreCheckpoint("cp-1")
	if a.State().Session.Restore != nil {
		t.Fatal("offline must not open the restore dialog")
	}
	if a.State().Session.Err == "" {
		t.Fatal("offline restore should explain itself")
	}
}
