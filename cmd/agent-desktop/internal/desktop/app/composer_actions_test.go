package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeComposer struct {
	mu sync.Mutex

	appendCalls  []hubclient.AppendUserMessageInput
	appendResult hubclient.AppendUserMessageResult
	appendErr    error
	appendGate   chan struct{}

	closeCalls  []hubclient.CloseSessionInput
	closeResult hubclient.CloseSessionResult
	closeErr    error
	closeGate   chan struct{}
}

func (f *fakeComposer) AppendUserMessage(_ context.Context, in hubclient.AppendUserMessageInput) (hubclient.AppendUserMessageResult, error) {
	f.mu.Lock()
	f.appendCalls = append(f.appendCalls, in)
	gate := f.appendGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appendErr != nil {
		return hubclient.AppendUserMessageResult{}, f.appendErr
	}
	return f.appendResult, nil
}

func (f *fakeComposer) CloseSession(_ context.Context, in hubclient.CloseSessionInput) (hubclient.CloseSessionResult, error) {
	f.mu.Lock()
	f.closeCalls = append(f.closeCalls, in)
	gate := f.closeGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closeErr != nil {
		return hubclient.CloseSessionResult{}, f.closeErr
	}
	return f.closeResult, nil
}

func (f *fakeComposer) lastAppend() (hubclient.AppendUserMessageInput, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.appendCalls) == 0 {
		return hubclient.AppendUserMessageInput{}, 0
	}
	return f.appendCalls[len(f.appendCalls)-1], len(f.appendCalls)
}

func (f *fakeComposer) lastClose() (hubclient.CloseSessionInput, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.closeCalls) == 0 {
		return hubclient.CloseSessionInput{}, 0
	}
	return f.closeCalls[len(f.closeCalls)-1], len(f.closeCalls)
}

func newComposerTestApp(t *testing.T, composer *fakeComposer, files *fakeFilesAPI, dialogs *fakeFileDialogs) (*App, *fakeStreams) {
	t.Helper()
	streams := &fakeStreams{}
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	a := New(Options{
		Auth:      auth,
		Board:     &fakeBoard{},
		Approvals: &fakeApprovals{},
		Streams:   streams,
		Cache:     newFakeCache(),
		Files:     files,
		Dialogs:   dialogs,
		Composer:  composer,
		Now:       func() time.Time { return time.Unix(1_700_000_000, 0) },
		Logger:    logger,
	})
	a.Start(context.Background())
	t.Cleanup(a.Stop)
	if err := a.Login(context.Background(), "a@example.invalid", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)
	return a, streams
}

// seedWaitingSession emits the Hub snapshot the stream would deliver for an
// idle interactive session with one user/assistant branch.
func seedWaitingSession(t *testing.T, a *App, streams *fakeStreams, status string) {
	t.Helper()
	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventSnapshot,
		EventID: "1:snap",
		Snapshot: &hubclient.SessionSnapshot{
			SessionID:   "s1",
			WorkspaceID: "ws-1",
			Status:      status,
			HeadMessage: "m2",
			Messages: []hubclient.SessionMessage{
				{ID: "m1", Role: "MESSAGE_ROLE_USER", Status: "MESSAGE_STATUS_COMPLETED",
					Blocks: []hubclient.SessionBlock{{ID: "b1", SeqIndex: 0, BlockType: "text", Content: "first"}}},
				{ID: "m2", ParentID: "m1", Role: "MESSAGE_ROLE_ASSISTANT", Status: "MESSAGE_STATUS_COMPLETED",
					Blocks: []hubclient.SessionBlock{{ID: "b2", SeqIndex: 0, BlockType: "text", Content: "reply"}}},
			},
		},
	})
	st := a.State()
	if st.Session.SessionID != "s1" || len(st.Session.Messages) != 2 {
		t.Fatalf("seeded session = %+v", st.Session)
	}
}

func TestSessionComposerGatingByStatus(t *testing.T) {
	api := &fakeComposer{}
	files := &fakeFilesAPI{}
	a, streams := newComposerTestApp(t, api, files, &fakeFileDialogs{})

	seedWaitingSession(t, a, streams, "SESSION_STATUS_ACTIVE")
	st := a.State()
	if st.SessionComposerMode() != ComposerModeWorking {
		t.Fatalf("active mode = %q", st.SessionComposerMode())
	}
	if st.SessionCanCompose() || st.SessionCanAttach() || st.SessionCanClose() {
		t.Fatalf("active session must disable the composer: %+v", st.Session)
	}
	streams.emit(hubclient.SessionEvent{Kind: hubclient.SessionEventStatus, EventID: "2:s",
		Status: &hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_WAITING_APPROVAL"}})
	st = a.State()
	if st.SessionCanCompose() || st.SessionCanClose() {
		t.Fatalf("waiting_approval must disable the composer: %+v", st.Session)
	}
	streams.emit(hubclient.SessionEvent{Kind: hubclient.SessionEventStatus, EventID: "3:s",
		Status: &hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_WAITING_INPUT"}})
	st = a.State()
	if st.SessionComposerMode() != ComposerModeReady || !st.SessionCanCompose() || !st.SessionCanAttach() || !st.SessionCanClose() {
		t.Fatalf("waiting_input must enable the composer: %+v", st.Session)
	}
	streams.emit(hubclient.SessionEvent{Kind: hubclient.SessionEventStatus, EventID: "4:s",
		Status: &hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_COMPLETED"}})
	st = a.State()
	if st.SessionComposerMode() != ComposerModeTerminal || st.SessionCanCompose() || st.SessionCanClose() {
		t.Fatalf("terminal must disable the composer: %+v", st.Session)
	}
}

func TestSendSessionMessageOptimisticThenReconciled(t *testing.T) {
	api := &fakeComposer{appendResult: hubclient.AppendUserMessageResult{
		MessageID: "m3", HeadMessageID: "m3", Status: "SESSION_STATUS_WAITING_INPUT",
	}}
	a, streams := newComposerTestApp(t, api, &fakeFilesAPI{}, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	a.SetSessionDraft("next step")
	a.SendSessionMessage()
	waitFor(t, "follow-up reconciled", func() bool {
		st := a.State()
		return st.Session.Composer.Pending != nil && st.Session.Composer.Pending.MessageID == "m3" && !st.Session.Composer.Sending
	})
	st := a.State()
	if len(st.Session.Messages) != 3 || st.Session.Messages[2].ID != "m3" || st.Session.Messages[2].Role != "user" {
		t.Fatalf("messages = %+v", st.Session.Messages)
	}
	var texts []string
	for _, b := range st.Session.Blocks {
		if b.MessageID == "m3" {
			texts = append(texts, b.Content)
		}
	}
	if len(texts) != 1 || texts[0] != "next step" {
		t.Fatalf("optimistic blocks = %+v", st.Session.Blocks)
	}
	if st.Session.HeadMessageID != "m3" {
		t.Fatalf("head = %q", st.Session.HeadMessageID)
	}
	if st.SessionComposerMode() != ComposerModeWaiting || st.SessionCanSend() {
		t.Fatalf("pending follow-up must disable send: %+v", st.Session)
	}
	if st.Session.Composer.Draft != "" {
		t.Fatalf("draft not cleared: %q", st.Session.Composer.Draft)
	}
	in, n := api.lastAppend()
	if n != 1 {
		t.Fatalf("append calls = %d", n)
	}
	if in.WorkspaceID != "ws-1" || in.SessionID != "s1" || in.IdempotencyKey == "" {
		t.Fatalf("append input = %+v", in)
	}
	if len(in.Blocks) != 1 || in.Blocks[0].Type != hubclient.MessageBlockText || in.Blocks[0].Content != "next step" {
		t.Fatalf("append blocks = %+v", in.Blocks)
	}

	// The agent picks the turn up, then parks the session again: the queued
	// follow-up clears and the composer becomes ready.
	streams.emit(hubclient.SessionEvent{Kind: hubclient.SessionEventStatus, EventID: "2:a",
		Status: &hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_ACTIVE"}})
	if mode := a.State().SessionComposerMode(); mode != ComposerModeWorking {
		t.Fatalf("active mode = %q", mode)
	}
	streams.emit(hubclient.SessionEvent{Kind: hubclient.SessionEventStatus, EventID: "3:w",
		Status: &hubclient.SessionStatusEvent{NewStatus: "SESSION_STATUS_WAITING_INPUT"}})
	waitFor(t, "pending cleared", func() bool {
		return a.State().Session.Composer.Pending == nil
	})
	if !a.State().SessionCanCompose() {
		t.Fatalf("composer not ready after turn end: %+v", a.State().Session)
	}
}

func TestSendSessionMessageRollsBackOnRejection(t *testing.T) {
	api := &fakeComposer{appendErr: connect.NewError(connect.CodeFailedPrecondition,
		errors.New("a follow-up turn is already pending"))}
	a, streams := newComposerTestApp(t, api, &fakeFilesAPI{}, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	a.SetSessionDraft("retry me")
	a.SendSessionMessage()
	waitFor(t, "rollback", func() bool {
		return a.State().Session.Composer.Err != "" && !a.State().Session.Composer.Sending
	})
	st := a.State()
	if st.Session.Composer.Draft != "retry me" {
		t.Fatalf("draft not restored: %q", st.Session.Composer.Draft)
	}
	if st.Session.Composer.Pending != nil {
		t.Fatalf("pending left behind: %+v", st.Session.Composer.Pending)
	}
	if len(st.Session.Messages) != 2 {
		t.Fatalf("optimistic message was not rolled back: %+v", st.Session.Messages)
	}
	if !strings.Contains(st.Session.Composer.Err, "idle") {
		t.Fatalf("error = %q", st.Session.Composer.Err)
	}
}

func TestSessionAttachmentUploadAndSendBlock(t *testing.T) {
	api := &fakeComposer{appendResult: hubclient.AppendUserMessageResult{
		MessageID: "m3", HeadMessageID: "m3", Status: "SESSION_STATUS_WAITING_INPUT",
	}}
	files := &fakeFilesAPI{
		upload:  hubclient.UploadTicket{AttachmentID: "att-1", URL: "https://objects.example/put/1", AlreadyVerified: true},
		confirm: testAttachment("att-1", "pixel.png", "image/png", 64),
	}
	a, streams := newComposerTestApp(t, api, files, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	path := writeTempFile(t, "pixel.png", existingTestPNG(t))
	if err := a.uploadSessionAttachment(path); err != nil {
		t.Fatalf("upload: %v", err)
	}
	files.mu.Lock()
	if len(files.uploadInput) != 1 || files.uploadInput[0].SessionID != "s1" {
		t.Fatalf("upload inputs = %+v", files.uploadInput)
	}
	files.mu.Unlock()
	st := a.State()
	if len(st.Session.Composer.Attachments) != 1 || st.Session.Composer.Attachments[0].ID != "att-1" {
		t.Fatalf("composer attachments = %+v", st.Session.Composer.Attachments)
	}
	if st.Session.Attachments["att-1"].Filename != "pixel.png" {
		t.Fatalf("session attachment metadata = %+v", st.Session.Attachments)
	}

	a.SendSessionMessage()
	waitFor(t, "attachment follow-up reconciled", func() bool {
		st := a.State()
		return st.Session.Composer.Pending != nil && st.Session.Composer.Pending.MessageID == "m3" && !st.Session.Composer.Sending
	})
	in, _ := api.lastAppend()
	if len(in.Blocks) != 1 || in.Blocks[0].Type != hubclient.MessageBlockAttachment || in.Blocks[0].AttachmentID != "att-1" {
		t.Fatalf("append blocks = %+v", in.Blocks)
	}
}

func TestSessionAttachmentRejectsUnsupportedType(t *testing.T) {
	files := &fakeFilesAPI{}
	a, streams := newComposerTestApp(t, &fakeComposer{}, files, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	path := writeTempFile(t, "notes.txt", []byte("hello"))
	if err := a.uploadSessionAttachment(path); err == nil {
		t.Fatal("unsupported attachment was accepted")
	}
	files.mu.Lock()
	calls := len(files.uploadInput)
	files.mu.Unlock()
	if calls != 0 {
		t.Fatalf("quota was reserved for a rejected file: %d", calls)
	}
	if a.State().Session.Composer.Err == "" {
		t.Fatal("rejection was not surfaced")
	}
}

func TestCloseSessionConfirmationAndCompletion(t *testing.T) {
	api := &fakeComposer{closeResult: hubclient.CloseSessionResult{
		Transitioned: true, Status: "SESSION_STATUS_COMPLETED",
	}}
	a, streams := newComposerTestApp(t, api, &fakeFilesAPI{}, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	a.RequestCloseSession()
	if !a.State().Session.Composer.CloseConfirm {
		t.Fatal("close confirmation not opened")
	}
	a.ConfirmCloseSession()
	waitFor(t, "session closed", func() bool {
		st := a.State()
		return st.SessionStatusName() == "completed" && !st.Session.Composer.Closing
	})
	st := a.State()
	if st.SessionComposerMode() != ComposerModeTerminal || st.SessionCanCompose() || st.SessionCanClose() {
		t.Fatalf("closed session composer = %+v", st.Session)
	}
	if st.Session.Composer.Notice == "" {
		t.Fatal("completion notice missing")
	}
	if st.Session.Composer.CloseConfirm {
		t.Fatal("confirmation left open")
	}
	in, n := api.lastClose()
	if n != 1 || in.WorkspaceID != "ws-1" || in.SessionID != "s1" || in.Abort || in.IdempotencyKey == "" {
		t.Fatalf("close input = %+v (calls %d)", in, n)
	}
}

func TestCloseSessionBusyKeepsComposerIdle(t *testing.T) {
	api := &fakeComposer{closeErr: connect.NewError(connect.CodeFailedPrecondition,
		errors.New("stop the running turn before closing the session"))}
	a, streams := newComposerTestApp(t, api, &fakeFilesAPI{}, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	a.RequestCloseSession()
	a.ConfirmCloseSession()
	waitFor(t, "close rejected", func() bool {
		return a.State().Session.Composer.Err != "" && !a.State().Session.Composer.Closing
	})
	st := a.State()
	if st.SessionStatusName() != "waiting_input" || !st.SessionCanCompose() {
		t.Fatalf("busy rejection must keep the composer usable: %+v", st.Session)
	}
}

func TestStaleFollowUpResponseIsDropped(t *testing.T) {
	gate := make(chan struct{})
	api := &fakeComposer{
		appendResult: hubclient.AppendUserMessageResult{MessageID: "m3", HeadMessageID: "m3", Status: "SESSION_STATUS_WAITING_INPUT"},
		appendGate:   gate,
	}
	a, streams := newComposerTestApp(t, api, &fakeFilesAPI{}, &fakeFileDialogs{})
	seedWaitingSession(t, a, streams, "SESSION_STATUS_WAITING_INPUT")

	a.SetSessionDraft("first session only")
	a.SendSessionMessage()
	waitFor(t, "append in flight", func() bool {
		_, n := api.lastAppend()
		return n == 1
	})
	a.FocusSession("s2")
	close(gate)
	time.Sleep(30 * time.Millisecond)
	st := a.State()
	if st.Session.SessionID != "s2" || len(st.Session.Messages) != 0 || st.Session.Composer.Err != "" {
		t.Fatalf("stale response mutated the new session: %+v", st.Session)
	}
}

func existingTestPNG(t *testing.T) []byte {
	t.Helper()
	// 1x1 transparent PNG.
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}
