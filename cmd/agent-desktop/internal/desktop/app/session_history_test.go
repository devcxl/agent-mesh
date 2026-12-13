package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeHistoryAPI struct {
	mu    sync.Mutex
	page  hubclient.MessagePage
	err   error
	input hubclient.ListMessagesInput
	calls int
	// gate blocks ListMessages until closed so a test can land a page after a
	// branch reload; started/done signal the request's lifecycle.
	gate    chan struct{}
	started chan struct{}
	done    chan struct{}
}

func (f *fakeHistoryAPI) ListMessages(_ context.Context, in hubclient.ListMessagesInput) (hubclient.MessagePage, error) {
	f.mu.Lock()
	f.input = in
	f.calls++
	page, err := f.page, f.err
	gate := f.gate
	started := f.started
	f.mu.Unlock()
	if started != nil {
		select {
		case <-started:
		default:
			close(started)
		}
	}
	if gate != nil {
		<-gate
	}
	if f.done != nil {
		select {
		case <-f.done:
		default:
			close(f.done)
		}
	}
	if err != nil {
		return hubclient.MessagePage{}, err
	}
	return page, nil
}

func newHistoryTestApp(t *testing.T, history *fakeHistoryAPI, messages ...hubclient.SessionMessage) *App {
	t.Helper()
	var api SessionHistoryAPI
	if history != nil {
		api = history
	}
	a := New(Options{
		SessionHistory: api,
		Now:            func() time.Time { return time.Unix(1_700_000_000, 0) },
	})
	a.mu.Lock()
	a.state.Phase = PhaseReady
	a.state.CurrentWorkspace = "ws-1"
	a.session.Reset("s1", "ws-1")
	snap := hubclient.SessionSnapshot{SessionID: "s1", WorkspaceID: "ws-1", Status: "SESSION_STATUS_ACTIVE", Messages: messages}
	if len(messages) > 0 {
		snap.HeadMessage = messages[len(messages)-1].ID
	}
	a.session.ApplySnapshot(snap, "")
	a.state.Session = sessionStateFrom(a.session.Snapshot(), SessionState{})
	a.state.Session.SessionID = "s1"
	a.state.Session.Source = SourceLive
	a.mu.Unlock()
	return a
}

func historyMessage(id, content string) hubclient.SessionMessage {
	return hubclient.SessionMessage{
		ID: id, Role: "assistant", Status: "completed",
		Blocks: []hubclient.SessionBlock{{ID: "b-" + id, SeqIndex: 0, BlockType: "text", Content: content}},
	}
}

func waitForHistory(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLoadOlderMessagesPrependsPage(t *testing.T) {
	history := &fakeHistoryAPI{page: hubclient.MessagePage{
		Messages:      []hubclient.SessionMessage{historyMessage("m1", "older")},
		NextPageToken: "",
	}}
	a := newHistoryTestApp(t, history, historyMessage("m2", "newer"))

	a.LoadOlderMessages()
	waitForHistory(t, "older message prepended", func() bool {
		st := a.State()
		return !st.Session.HistoryLoading && len(st.Session.Messages) == 2
	})
	st := a.State()
	if st.Session.Messages[0].ID != "m1" || st.Session.Messages[1].ID != "m2" {
		t.Fatalf("messages = %+v", st.Session.Messages)
	}
	if !st.Session.HistoryExhausted {
		t.Fatal("history not marked exhausted after an empty next token")
	}
	history.mu.Lock()
	input := history.input
	history.mu.Unlock()
	if input.SessionID != "s1" || input.BeforeMessageID != "m2" || input.PageToken != "" {
		t.Fatalf("request = %+v", input)
	}
	if input.Direction != hubclient.MessagesBackward || input.Limit != historyPageSize {
		t.Fatalf("direction/limit = %q/%d", input.Direction, input.Limit)
	}
}

func TestLoadOlderMessagesUsesPageToken(t *testing.T) {
	history := &fakeHistoryAPI{page: hubclient.MessagePage{
		Messages:      []hubclient.SessionMessage{historyMessage("m1", "older")},
		NextPageToken: "token-2",
	}}
	a := newHistoryTestApp(t, history, historyMessage("m2", "newer"))
	a.mu.Lock()
	a.state.Session.HistoryPageToken = "token-1"
	a.mu.Unlock()
	a.LoadOlderMessages()
	waitForHistory(t, "first older page", func() bool {
		st := a.State()
		return !st.Session.HistoryLoading && len(st.Session.Messages) == 2
	})
	history.mu.Lock()
	first := history.input
	history.mu.Unlock()
	if first.PageToken != "token-1" {
		t.Fatalf("first page token = %q", first.PageToken)
	}
	st := a.State()
	if st.Session.HistoryPageToken != "token-2" || st.Session.HistoryExhausted {
		t.Fatalf("history state = %+v", st.Session)
	}
}

func TestLoadOlderMessagesReportsErrors(t *testing.T) {
	history := &fakeHistoryAPI{err: errors.New("history down")}
	a := newHistoryTestApp(t, history, historyMessage("m2", "newer"))
	a.LoadOlderMessages()
	waitForHistory(t, "history error", func() bool {
		return !a.State().Session.HistoryLoading && a.State().Session.HistoryErr != ""
	})
	if !strings.Contains(a.State().Session.HistoryErr, "history down") {
		t.Fatalf("err = %q", a.State().Session.HistoryErr)
	}
}

func TestLoadOlderMessagesWithoutService(t *testing.T) {
	a := newHistoryTestApp(t, nil, historyMessage("m1", "x"))
	a.LoadOlderMessages()
	if a.State().Session.HistoryErr == "" {
		t.Fatal("missing history service not reported")
	}
}
