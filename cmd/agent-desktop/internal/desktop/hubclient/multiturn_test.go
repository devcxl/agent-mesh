package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

type multiturnStub struct {
	hubv1connect.UnimplementedHubControlServiceHandler

	mu sync.Mutex

	appendReq  *hubv1.AppendUserMessageRequest
	appendResp *hubv1.AppendUserMessageResponse
	appendErr  error

	closeReq  *hubv1.CloseSessionRequest
	closeResp *hubv1.CloseSessionResponse
	closeErr  error
}

func (s *multiturnStub) AppendUserMessage(_ context.Context, req *connect.Request[hubv1.AppendUserMessageRequest]) (*connect.Response[hubv1.AppendUserMessageResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendReq = req.Msg
	if s.appendErr != nil {
		return nil, s.appendErr
	}
	return connect.NewResponse(s.appendResp), nil
}

func (s *multiturnStub) CloseSession(_ context.Context, req *connect.Request[hubv1.CloseSessionRequest]) (*connect.Response[hubv1.CloseSessionResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeReq = req.Msg
	if s.closeErr != nil {
		return nil, s.closeErr
	}
	return connect.NewResponse(s.closeResp), nil
}

func newMultiturnClient(t *testing.T, stub *multiturnStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(stub))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAppendUserMessageSendsBlocksAndMapsResponse(t *testing.T) {
	pending := time.Now().UTC().Truncate(time.Second)
	persisted := pending.Add(time.Millisecond)
	stub := &multiturnStub{appendResp: &hubv1.AppendUserMessageResponse{
		MessageId:     "m2",
		HeadMessageId: "m2",
		Deduplicated:  true,
		Status:        hubv1.SessionStatus_SESSION_STATUS_WAITING_INPUT,
		PendingTurnAt: timestamppb.New(pending),
		PersistedAt:   timestamppb.New(persisted),
	}}
	c := newMultiturnClient(t, stub)

	res, err := c.AppendUserMessage(context.Background(), AppendUserMessageInput{
		WorkspaceID:    "ws-1",
		SessionID:      "s1",
		IdempotencyKey: "key-1",
		Blocks: []MessageBlock{
			{Type: "text", Content: "next step"},
			{Type: "ATTACHMENT", AttachmentID: "att-1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := stub.appendReq
	if req.GetWorkspaceId() != "ws-1" || req.GetSessionId() != "s1" || req.GetIdempotencyKey() != "key-1" {
		t.Fatalf("request = %+v", req)
	}
	if len(req.GetBlocks()) != 2 {
		t.Fatalf("blocks = %+v", req.GetBlocks())
	}
	if req.GetBlocks()[0].GetBlockType() != hubv1.BlockType_BLOCK_TYPE_TEXT ||
		req.GetBlocks()[0].GetContent() != "next step" || req.GetBlocks()[0].GetSeqIndex() != 0 {
		t.Fatalf("text block = %+v", req.GetBlocks()[0])
	}
	if req.GetBlocks()[1].GetBlockType() != hubv1.BlockType_BLOCK_TYPE_ATTACHMENT ||
		req.GetBlocks()[1].GetAttachmentId() != "att-1" || req.GetBlocks()[1].GetSeqIndex() != 1 {
		t.Fatalf("attachment block = %+v", req.GetBlocks()[1])
	}
	if res.MessageID != "m2" || res.HeadMessageID != "m2" || !res.Deduplicated {
		t.Fatalf("result = %+v", res)
	}
	if res.Status != "SESSION_STATUS_WAITING_INPUT" {
		t.Fatalf("status = %q", res.Status)
	}
	if !res.PendingTurnAt.Equal(pending) || !res.PersistedAt.Equal(persisted) {
		t.Fatalf("timestamps = %v / %v", res.PendingTurnAt, res.PersistedAt)
	}
}

func TestAppendUserMessageValidatesLocally(t *testing.T) {
	c := newMultiturnClient(t, &multiturnStub{})
	cases := []AppendUserMessageInput{
		{SessionID: "s1", IdempotencyKey: "k", Blocks: []MessageBlock{{Type: "text", Content: "x"}}},
		{WorkspaceID: "ws", IdempotencyKey: "k", Blocks: []MessageBlock{{Type: "text", Content: "x"}}},
		{WorkspaceID: "ws", SessionID: "s1", Blocks: []MessageBlock{{Type: "text", Content: "x"}}},
		{WorkspaceID: "ws", SessionID: "s1", IdempotencyKey: "k"},
	}
	for i, in := range cases {
		if _, err := c.AppendUserMessage(context.Background(), in); err == nil {
			t.Fatalf("case %d accepted an invalid request", i)
		}
	}
	if _, err := c.AppendUserMessage(context.Background(), AppendUserMessageInput{
		WorkspaceID: "ws", SessionID: "s1", IdempotencyKey: "k",
		Blocks: []MessageBlock{{Type: "tool_use", Content: "x"}},
	}); !errors.Is(err, ErrSessionAttachment) {
		t.Fatalf("unsupported block err = %v", err)
	}
}

func TestAppendUserMessageMapsHubRejections(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"terminal", connect.NewError(connect.CodeFailedPrecondition, errors.New("session is terminal (completed)")), SessionErrorTerminal},
		{"busy", connect.NewError(connect.CodeFailedPrecondition, errors.New("a follow-up turn is already pending")), SessionErrorBusy},
		{"budget", connect.NewError(connect.CodeResourceExhausted, errors.New("session budget is exhausted")), SessionErrorBudget},
		{"attachment", connect.NewError(connect.CodeInvalidArgument, errors.New("attachment att-1 has unsupported mime type")), SessionErrorAttachment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &multiturnStub{appendErr: tc.err}
			c := newMultiturnClient(t, stub)
			_, err := c.AppendUserMessage(context.Background(), AppendUserMessageInput{
				WorkspaceID: "ws", SessionID: "s1", IdempotencyKey: "k",
				Blocks: []MessageBlock{{Type: "text", Content: "x"}},
			})
			if err == nil {
				t.Fatal("append succeeded")
			}
			if got := SessionErrorKind(err); got != tc.want {
				t.Fatalf("kind = %q, want %q (err %v)", got, tc.want, err)
			}
		})
	}
}

func TestCloseSessionSendsRequestAndMapsResponse(t *testing.T) {
	stub := &multiturnStub{closeResp: &hubv1.CloseSessionResponse{
		Transitioned:  true,
		Status:        hubv1.SessionStatus_SESSION_STATUS_COMPLETED,
		LeaseReleased: true,
	}}
	c := newMultiturnClient(t, stub)

	res, err := c.CloseSession(context.Background(), CloseSessionInput{
		WorkspaceID:    "ws-1",
		SessionID:      "s1",
		Abort:          false,
		Reason:         "done",
		IdempotencyKey: "close-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := stub.closeReq
	if req.GetWorkspaceId() != "ws-1" || req.GetSessionId() != "s1" || req.GetReason() != "done" || req.GetAbort() {
		t.Fatalf("request = %+v", req)
	}
	if req.GetIdempotencyKey() != "close-1" {
		t.Fatalf("idempotency = %q", req.GetIdempotencyKey())
	}
	if !res.Transitioned || res.Status != "SESSION_STATUS_COMPLETED" || !res.LeaseReleased {
		t.Fatalf("result = %+v", res)
	}
}

func TestAppendUserMessageKeepsPermissionDenied(t *testing.T) {
	stub := &multiturnStub{appendErr: connect.NewError(connect.CodePermissionDenied,
		errors.New("workspace role cannot append"))}
	c := newMultiturnClient(t, stub)
	_, err := c.AppendUserMessage(context.Background(), AppendUserMessageInput{
		WorkspaceID: "ws", SessionID: "s1", IdempotencyKey: "k",
		Blocks: []MessageBlock{{Type: "text", Content: "x"}},
	})
	if !IsPermissionDenied(err) {
		t.Fatalf("err = %v, want a permission error", err)
	}
}

func TestCloseSessionMapsBusy(t *testing.T) {
	stub := &multiturnStub{closeErr: connect.NewError(connect.CodeFailedPrecondition,
		errors.New("stop the running turn before closing the session"))}
	c := newMultiturnClient(t, stub)
	_, err := c.CloseSession(context.Background(), CloseSessionInput{
		WorkspaceID: "ws", SessionID: "s1", IdempotencyKey: "k",
	})
	if got := SessionErrorKind(err); got != SessionErrorBusy {
		t.Fatalf("kind = %q (err %v)", got, err)
	}
}

func TestUploadAttachmentUsesSessionScopedUpload(t *testing.T) {
	var putBody []byte
	var putPath string
	objectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		putPath = r.URL.Path
		putBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(objectSrv.Close)

	data := []byte("png-bytes")
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	stub := &storageStub{
		createResp: &hubv1.CreateUploadURLResponse{
			AttachmentId:  "att-9",
			UploadUrl:     objectSrv.URL + "/objects/pixel.png",
			UploadHeaders: map[string]string{"Content-Type": "image/png"},
		},
		confirmResp: &hubv1.ConfirmUploadResponse{Attachment: &hubv1.Attachment{
			Id: "att-9", WorkspaceId: "ws-1", SessionId: "s1", Filename: "pixel.png",
			MimeType: "image/png", SizeBytes: int64(len(data)), Sha256: sha,
			UploadStatus: hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED,
		}},
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewStorageServiceHandler(stub))
	hubSrv := httptest.NewServer(mux)
	t.Cleanup(hubSrv.Close)
	c, err := New(Config{BaseURL: hubSrv.URL, Store: &MemoryTokenStore{}})
	if err != nil {
		t.Fatal(err)
	}

	att, err := c.UploadAttachment(context.Background(), AttachmentUploadInput{
		WorkspaceID:    "ws-1",
		SessionID:      "s1",
		Filename:       "pixel.png",
		MimeType:       "image/png",
		SizeBytes:      int64(len(data)),
		SHA256:         sha,
		Data:           data,
		IdempotencyKey: "up-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := stub.createReq
	if req.GetSessionId() != "s1" || req.GetSha256() != sha || req.GetSizeBytes() != int64(len(data)) {
		t.Fatalf("create request = %+v", req)
	}
	if req.GetKind() != hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD {
		t.Fatalf("kind = %v", req.GetKind())
	}
	if putPath != "/objects/pixel.png" || string(putBody) != string(data) {
		t.Fatalf("PUT = %q %q", putPath, putBody)
	}
	if stub.confirmReq.GetAttachmentId() != "att-9" {
		t.Fatalf("confirm request = %+v", stub.confirmReq)
	}
	if att.ID != "att-9" || att.Filename != "pixel.png" || att.SizeBytes != int64(len(data)) {
		t.Fatalf("attachment = %+v", att)
	}
}

func TestUploadAttachmentValidatesSessionScope(t *testing.T) {
	c := newStorageTestClient(t, &storageStub{})
	_, err := c.UploadAttachment(context.Background(), AttachmentUploadInput{
		WorkspaceID: "ws", Filename: "a.png", MimeType: "image/png",
		Data: []byte("x"), SHA256: strings.Repeat("a", 64),
	})
	if !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("err = %v", err)
	}
}
