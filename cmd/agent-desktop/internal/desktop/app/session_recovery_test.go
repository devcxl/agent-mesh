package app

import (
	"context"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func newSessionAppWithCache(streams *fakeStreams, cache *fakeCache) *App {
	a := New(Options{
		Auth:      &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}},
		Board:     &fakeBoard{},
		Approvals: &fakeApprovals{},
		Streams:   streams,
		Cache:     cache,
		Now:       func() time.Time { return time.Unix(1000, 0) },
	})
	a.Start(context.Background())
	return a
}

func snapshotEvent(eventID, sessionID, head, summary string, messages ...hubclient.SessionMessage) hubclient.SessionEvent {
	return hubclient.SessionEvent{
		Kind:    hubclient.SessionEventSnapshot,
		EventID: eventID,
		Snapshot: &hubclient.SessionSnapshot{
			SessionID:   sessionID,
			WorkspaceID: "ws-1",
			Status:      "SESSION_STATUS_ACTIVE",
			HeadMessage: head,
			Summary:     summary,
			Messages:    messages,
		},
	}
}

func textMessage(id, role, content string) hubclient.SessionMessage {
	return hubclient.SessionMessage{
		ID: id, Role: role, Status: "completed",
		Blocks: []hubclient.SessionBlock{{ID: "b-" + id, SeqIndex: 0, BlockType: "text", Content: content}},
	}
}

func TestFocusSessionFreshOpenIgnoresCachedCursorAndLoadsSnapshot(t *testing.T) {
	cache := newFakeCache()
	if err := cache.SaveSessionCursor(context.Background(), "s1", "7:abc"); err != nil {
		t.Fatal(err)
	}
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, cache)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)
	if got := streams.lastCursor(); got != "" {
		t.Fatalf("fresh open resumed from cached cursor %q; want an empty cursor for a snapshot", got)
	}
	if got := a.State().Session.LastEventID; got != "" {
		t.Fatalf("fresh open LastEventID = %q, want empty", got)
	}

	streams.emit(snapshotEvent("8:snap", "s1", "m1", "", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "hello")))
	waitFor(t, "snapshot applied", func() bool {
		st := a.State()
		return len(st.Session.Messages) == 1 && st.Session.Messages[0].ID == "m1"
	})
}

func TestFocusSessionRestartWithSameCacheLoadsSnapshot(t *testing.T) {
	cache := newFakeCache()
	streams1 := &fakeStreams{}
	a1 := newSessionAppWithCache(streams1, cache)
	if err := a1.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a1.FocusSession("s1")
	waitFor(t, "first stream", streams1.handlerReady)
	streams1.emit(snapshotEvent("3:snap", "s1", "m1", "", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "hello")))
	waitFor(t, "first transcript", func() bool { return len(a1.State().Session.Messages) == 1 })
	streams1.cursor("9:evt")
	waitFor(t, "cursor cached", func() bool {
		cursor, _ := cache.LoadSessionCursor(context.Background(), "s1")
		return cursor == "9:evt"
	})
	a1.Stop()

	// A new process keeps the SQLite cache but starts with an empty transcript.
	streams2 := &fakeStreams{}
	a2 := newSessionAppWithCache(streams2, cache)
	defer a2.Stop()
	if err := a2.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a2.FocusSession("s1")
	waitFor(t, "restarted stream", streams2.handlerReady)
	if got := streams2.lastCursor(); got != "" {
		t.Fatalf("restart resumed from cached cursor %q; want snapshot", got)
	}
	streams2.emit(snapshotEvent("10:snap", "s1", "m1", "", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "hello")))
	waitFor(t, "restarted snapshot", func() bool { return len(a2.State().Session.Messages) == 1 })
}

func TestFocusSessionSequenceAToBToARequestsSnapshot(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}

	a.FocusSession("s1")
	waitFor(t, "stream A", streams.handlerReady)
	streams.emit(snapshotEvent("1:a", "s1", "ma", "", textMessage("ma", "MESSAGE_ROLE_ASSISTANT", "A")))
	streams.cursor("1:a")
	waitFor(t, "A transcript", func() bool { return len(a.State().Session.Messages) == 1 })

	a.FocusSession("s2")
	waitFor(t, "stream B", func() bool { return streams.streamCount() == 2 })
	streams.emit(snapshotEvent("1:b", "s2", "mb", "", textMessage("mb", "MESSAGE_ROLE_ASSISTANT", "B")))
	streams.cursor("1:b")
	waitFor(t, "B transcript", func() bool {
		st := a.State()
		return st.Session.SessionID == "s2" && len(st.Session.Messages) == 1
	})

	a.FocusSession("s1")
	waitFor(t, "stream A again", func() bool { return streams.streamCount() == 3 })
	if got := streams.lastCursor(); got != "" {
		t.Fatalf("A-to-B-to-A resumed from cursor %q; want snapshot", got)
	}
	streams.emit(snapshotEvent("2:a2", "s1", "ma", "", textMessage("ma", "MESSAGE_ROLE_ASSISTANT", "A")))
	waitFor(t, "A transcript restored", func() bool {
		st := a.State()
		return st.Session.SessionID == "s1" && len(st.Session.Messages) == 1 && st.Session.Messages[0].ID == "ma"
	})
}

func TestRefreshSessionEmptyStoreDropsCursor(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "stream", streams.handlerReady)
	a.mu.Lock()
	a.session.SetCursor("5:stale")
	a.state.Session.LastEventID = "5:stale"
	a.mu.Unlock()

	a.RefreshSession()
	waitFor(t, "reconnect stream", func() bool { return streams.streamCount() == 2 })
	if got := streams.lastCursor(); got != "" {
		t.Fatalf("reconnect with an empty store resumed from %q; want snapshot", got)
	}
	if got := a.State().Session.LastEventID; got != "" {
		t.Fatalf("LastEventID after empty-store reconnect = %q", got)
	}
}

func TestRefreshSessionKeepsCursorWhenMessagesHeld(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "stream", streams.handlerReady)
	streams.emit(snapshotEvent("4:snap", "s1", "m1", "", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "hello")))
	waitFor(t, "transcript", func() bool { return len(a.State().Session.Messages) == 1 })

	a.RefreshSession()
	waitFor(t, "reconnect stream", func() bool { return streams.streamCount() == 2 })
	if got := streams.lastCursor(); got != "4:snap" {
		t.Fatalf("in-session reconnect cursor = %q, want 4:snap", got)
	}
}

func TestLateOlderPageDroppedAfterBranchReload(t *testing.T) {
	history := &fakeHistoryAPI{
		page: hubclient.MessagePage{
			Messages: []hubclient.SessionMessage{historyMessage("m1", "older")},
		},
		gate:    make(chan struct{}),
		started: make(chan struct{}),
		done:    make(chan struct{}),
	}
	a := newHistoryTestApp(t, history, historyMessage("m2", "newer"))

	a.LoadOlderMessages()
	waitFor(t, "history request started", func() bool {
		select {
		case <-history.started:
			return true
		default:
			return false
		}
	})

	// A checkpoint restore rewrites the branch while the page is in flight.
	a.reloadSessionFromSnapshot("s1")
	close(history.gate)
	waitFor(t, "history request finished", func() bool {
		select {
		case <-history.done:
			return true
		default:
			return false
		}
	})
	time.Sleep(50 * time.Millisecond)

	st := a.State()
	if len(st.Session.Messages) != 0 {
		t.Fatalf("late page contaminated the restored transcript: %+v", st.Session.Messages)
	}
	if st.Session.HistoryLoading || st.Session.HistoryPageToken != "" {
		t.Fatalf("late page changed pagination: %+v", st.Session)
	}
}

func TestPeerCheckpointRestoreRefetchesSnapshot(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "stream", streams.handlerReady)
	streams.emit(snapshotEvent("1:snap", "s1", "m1", "old summary",
		textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "old branch")))
	waitFor(t, "old branch", func() bool { return len(a.State().Session.Messages) == 1 })

	a.mu.Lock()
	a.state.Session.HistoryPageToken = "page-1"
	a.mu.Unlock()

	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventStatus,
		EventID: "2:cp",
		Status: &hubclient.SessionStatusEvent{
			Reason: "checkpoint_restored", PreviousStatus: "SESSION_STATUS_ACTIVE",
			NewStatus: "SESSION_STATUS_ACTIVE", HeadMessageID: "m2",
		},
	})
	waitFor(t, "restore reload stream", func() bool { return streams.streamCount() == 2 })
	if got := streams.lastCursor(); got != "" {
		t.Fatalf("checkpoint reload resumed from %q; want snapshot", got)
	}
	st := a.State()
	if len(st.Session.Messages) != 0 || len(st.Session.Blocks) != 0 {
		t.Fatalf("old branch survived checkpoint restore: %+v", st.Session)
	}
	if st.Session.Summary != "" || st.Session.HistoryPageToken != "" || st.Session.LastEventID != "" {
		t.Fatalf("checkpoint restore did not clear stale view state: %+v", st.Session)
	}
	if st.Session.HeadMessageID != "m2" {
		t.Fatalf("restored head hint = %q, want m2", st.Session.HeadMessageID)
	}

	streams.emit(snapshotEvent("3:snap", "s1", "m2", "new summary",
		textMessage("m2", "MESSAGE_ROLE_ASSISTANT", "new branch")))
	waitFor(t, "restored snapshot", func() bool {
		st := a.State()
		return len(st.Session.Messages) == 1 && st.Session.Messages[0].ID == "m2"
	})
	st = a.State()
	if st.Session.Summary != "new summary" || st.Session.HeadMessageID != "m2" {
		t.Fatalf("snapshot summary/head = %q/%q", st.Session.Summary, st.Session.HeadMessageID)
	}

	// A replayed checkpoint_restored event must not start a third stream.
	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventStatus,
		EventID: "2:cp",
		Status: &hubclient.SessionStatusEvent{
			Reason: "checkpoint_restored", PreviousStatus: "SESSION_STATUS_ACTIVE",
			NewStatus: "SESSION_STATUS_ACTIVE", HeadMessageID: "m2",
		},
	})
	time.Sleep(20 * time.Millisecond)
	if got := streams.streamCount(); got != 2 {
		t.Fatalf("replayed checkpoint event opened another stream (count=%d)", got)
	}
}

func TestInitiatorCheckpointRestoreDoesNotDoubleStream(t *testing.T) {
	streams := &fakeStreams{}
	checkpoints := &fakeCheckpoints{
		req:     hubclient.RestoreCheckpointResult{NewHeadMessageID: "m2"},
		gate:    make(chan struct{}),
		started: make(chan struct{}),
	}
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
	a.FocusSession("s1")
	waitFor(t, "stream", streams.handlerReady)
	streams.emit(snapshotEvent("1:snap", "s1", "m1", "", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "old")))
	waitFor(t, "old branch", func() bool { return len(a.State().Session.Messages) == 1 })

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "restore RPC in flight", func() bool {
		select {
		case <-checkpoints.started:
			return true
		default:
			return false
		}
	})

	// The Hub publishes checkpoint_restored before the RPC reply. The app must
	// let the initiator's reload handle it, not open another stream.
	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventStatus,
		EventID: "2:cp",
		Status: &hubclient.SessionStatusEvent{
			Reason: "checkpoint_restored", PreviousStatus: "SESSION_STATUS_ACTIVE",
			NewStatus: "SESSION_STATUS_ACTIVE", HeadMessageID: "m2",
		},
	})
	if got := streams.streamCount(); got != 1 {
		t.Fatalf("checkpoint event while the initiator RPC was in flight opened a stream (count=%d)", got)
	}
	close(checkpoints.gate)
	waitFor(t, "initiator reload", func() bool { return streams.streamCount() == 2 })
	if got := streams.lastCursor(); got != "" {
		t.Fatalf("initiator reload cursor = %q, want empty", got)
	}
	streams.emit(snapshotEvent("3:snap", "s1", "m2", "", textMessage("m2", "MESSAGE_ROLE_ASSISTANT", "new")))
	waitFor(t, "restored branch", func() bool {
		st := a.State()
		return len(st.Session.Messages) == 1 && st.Session.Messages[0].ID == "m2"
	})
}

func TestStaleSnapshotFromSupersededStreamIgnored(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "stream s1", streams.handlerReady)
	stale := streams.handlerRef()

	a.FocusSession("s2")
	waitFor(t, "stream s2", func() bool { return streams.streamCount() == 2 })
	stale.OnEvent(snapshotEvent("9:old", "s1", "m-old", "", textMessage("m-old", "MESSAGE_ROLE_ASSISTANT", "stale")))

	st := a.State()
	if st.Session.SessionID != "s2" {
		t.Fatalf("stale snapshot changed the focused session: %+v", st.Session)
	}
	if len(st.Session.Messages) != 0 {
		t.Fatalf("stale snapshot applied to the new view: %+v", st.Session.Messages)
	}
}

func TestSnapshotCarriesCompactionAndResetsPagination(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionAppWithCache(streams, newFakeCache())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "stream", streams.handlerReady)
	a.mu.Lock()
	a.state.Session.HistoryPageToken = "old-token"
	a.state.Session.HistoryExhausted = true
	a.mu.Unlock()

	ev := snapshotEvent("1:snap", "s1", "m1", "summary", textMessage("m1", "MESSAGE_ROLE_ASSISTANT", "hi"))
	ev.Snapshot.CompactedUpToID = "c1"
	streams.emit(ev)
	waitFor(t, "snapshot", func() bool { return len(a.State().Session.Messages) == 1 })
	st := a.State()
	if st.Session.CompactedUpToMessageID != "c1" {
		t.Fatalf("CompactedUpToMessageID = %q, want c1", st.Session.CompactedUpToMessageID)
	}
	if st.Session.HistoryPageToken != "" || st.Session.HistoryExhausted {
		t.Fatalf("snapshot did not reset pagination: %+v", st.Session)
	}
}
