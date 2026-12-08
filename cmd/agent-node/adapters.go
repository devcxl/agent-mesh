package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// authInterceptor attaches the device Bearer token and workspace scope.
type authInterceptor struct {
	token       string
	workspaceID string
}

func (i *authInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if i.token != "" {
			req.Header().Set("Authorization", "Bearer "+i.token)
		}
		if i.workspaceID != "" {
			req.Header().Set("X-Workspace-Id", i.workspaceID)
		}
		return next(ctx, req)
	}
}

func (i *authInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if i.token != "" {
			conn.RequestHeader().Set("Authorization", "Bearer "+i.token)
		}
		if i.workspaceID != "" {
			conn.RequestHeader().Set("X-Workspace-Id", i.workspaceID)
		}
		return conn
	}
}

func (i *authInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func newHTTPClient(cfg *Config) (*http.Client, func(), error) {
	if !cfg.WGEnabled {
		return &http.Client{Timeout: 60 * time.Second}, func() {}, nil
	}
	if cfg.WGPrivateKey == "" || cfg.WGHubPublicKey == "" || cfg.WGHubEndpoint == "" || cfg.WGAssignedIP == "" {
		return nil, nil, errors.New("agent-node: wg-enabled requires private key, hub public key, endpoint and assigned IP")
	}
	kp := wgclient.KeyPair{PrivateKey: cfg.WGPrivateKey}
	pub, err := wgclient.PublicKeyFromPrivate(cfg.WGPrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("agent-node: derive wireguard public key: %w", err)
	}
	kp.PublicKey = pub
	client := wgclient.NewClient(wgclient.Config{
		Mode:          wgclient.ModeNetstack,
		InterfaceName: cfg.WGInterfaceName,
		KeyPair:       &kp,
		Transport:     &wgclient.MemoryTransportApplier{},
	})
	resp := &enrollmentv1.JoinMeshResponse{
		AssignedIp:   cfg.WGAssignedIP,
		MeshCidr:     cfg.WGMeshCIDR,
		HubPublicKey: cfg.WGHubPublicKey,
		HubEndpoint:  cfg.WGHubEndpoint,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.StartWithEnrollment(ctx, kp, resp); err != nil {
		return nil, nil, fmt.Errorf("agent-node: start wireguard dataplane: %w", err)
	}
	hc, err := client.HTTPClient(60 * time.Second)
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}
	return hc, func() { _ = client.Close() }, nil
}

// ---- lease adapter ---------------------------------------------------------

type leaseAdapter struct {
	client hubv1connect.HubControlServiceClient
}

func (a *leaseAdapter) AcquireWorktreeLease(ctx context.Context, req lease.AcquireRequest) (lease.AcquireResult, error) {
	pb := &hubv1.AcquireWorktreeLeaseRequest{
		WorktreeId:              req.WorktreeID,
		SessionId:               req.SessionID,
		ExpectedFencingToken:    req.ExpectedFencingToken,
		LeaseSeconds:            req.LeaseSeconds,
		ExecutionTimeoutSeconds: req.ExecutionTimeoutSecond,
		LeaseOwnerId:            req.LeaseOwnerID,
		IdempotencyKey:          req.IdempotencyKey,
	}
	resp, err := a.client.AcquireWorktreeLease(ctx, connect.NewRequest(pb))
	if err != nil {
		return lease.AcquireResult{}, err
	}
	return lease.AcquireResult{
		Acquired:            resp.Msg.GetAcquired(),
		FencingToken:        resp.Msg.GetFencingToken(),
		LeaseExpiresAt:      tsTime(resp.Msg.GetLeaseExpiresAt()),
		ExecutionDeadlineAt: tsTime(resp.Msg.GetExecutionDeadlineAt()),
		Reason:              resp.Msg.GetReason(),
	}, nil
}

func (a *leaseAdapter) RenewWorktreeLease(ctx context.Context, req lease.RenewRequest) (lease.RenewResult, error) {
	pb := &hubv1.RenewWorktreeLeaseRequest{
		WorktreeId:   req.WorktreeID,
		SessionId:    req.SessionID,
		FencingToken: req.FencingToken,
		LeaseSeconds: req.LeaseSeconds,
		LeaseOwnerId: req.LeaseOwnerID,
	}
	if req.ExecutionTimeoutSecond != nil {
		v := *req.ExecutionTimeoutSecond
		pb.ExecutionTimeoutSeconds = &v
	}
	resp, err := a.client.RenewWorktreeLease(ctx, connect.NewRequest(pb))
	if err != nil {
		return lease.RenewResult{}, err
	}
	return lease.RenewResult{
		Renewed:             resp.Msg.GetRenewed(),
		FencingToken:        resp.Msg.GetFencingToken(),
		LeaseExpiresAt:      tsTime(resp.Msg.GetLeaseExpiresAt()),
		ExecutionDeadlineAt: tsTime(resp.Msg.GetExecutionDeadlineAt()),
		Reason:              resp.Msg.GetReason(),
	}, nil
}

// ---- history adapter -------------------------------------------------------

type historyAdapter struct {
	client    hubv1connect.HubControlServiceClient
	sessionID string
}

func (a *historyAdapter) Snapshot(ctx context.Context) (*runtime.SessionSnapshot, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	stream, err := a.client.SubscribeSessionStream(ctx, connect.NewRequest(&hubv1.SubscribeSessionStreamRequest{
		SessionId: a.sessionID,
	}))
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	for stream.Receive() {
		msg := stream.Msg()
		snap := msg.GetSnapshot()
		if snap == nil {
			continue
		}
		return convertSnapshot(snap)
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("agent-node: session stream ended before snapshot")
}

func convertSnapshot(snap *hubv1.SessionSnapshot) (*runtime.SessionSnapshot, error) {
	out := &runtime.SessionSnapshot{
		Summary: snap.GetSummary(),
	}
	var err error
	if out.SessionID, err = parseOptionalUUID(snap.GetSessionId()); err != nil {
		return nil, err
	}
	if out.WorkspaceID, err = parseOptionalUUID(snap.GetWorkspaceId()); err != nil {
		return nil, err
	}
	if out.HeadMessageID, err = parseOptionalUUID(snap.GetHeadMessageId()); err != nil {
		return nil, err
	}
	if out.CompactedUpToMessageID, err = parseOptionalUUID(snap.GetCompactedUpToMessageId()); err != nil {
		return nil, err
	}
	for _, msg := range snap.GetMessages() {
		hm, err := convertMessage(msg)
		if err != nil {
			return nil, err
		}
		out.Messages = append(out.Messages, hm)
	}
	return out, nil
}

func convertMessage(msg *hubv1.SessionMessage) (runtime.HistoryMessage, error) {
	id, err := parseOptionalUUID(msg.GetId())
	if err != nil {
		return runtime.HistoryMessage{}, err
	}
	parent, err := parseOptionalUUID(msg.GetParentId())
	if err != nil {
		return runtime.HistoryMessage{}, err
	}
	out := runtime.HistoryMessage{
		ID:       id,
		ParentID: parent,
		Role:     fromProtoRole(msg.GetRole()),
		Status:   fromProtoMessageStatus(msg.GetStatus()),
	}
	for _, b := range msg.GetBlocks() {
		out.Blocks = append(out.Blocks, convertBlock(b))
	}
	return out, nil
}

func convertBlock(b *hubv1.MessageBlock) runtime.Block {
	blk := runtime.Block{
		Type:       fromProtoBlockType(b.GetBlockType()),
		BlockID:    b.GetId(),
		Content:    b.GetContent(),
		Payload:    json.RawMessage(b.GetPayloadJson()),
		ToolCallID: b.GetToolCallId(),
	}
	if blk.Type == protocol.BlockTypeThinking || len(blk.Payload) > 0 {
		var thinking protocol.ThinkingPayload
		if json.Unmarshal(blk.Payload, &thinking) == nil && (thinking.Signature != "" || thinking.Thinking != "" || thinking.ThoughtSignature != "") {
			blk.Thinking = &thinking
		}
	}
	if blk.Type == protocol.BlockTypeToolUse {
		blk.ToolName = payloadString(blk.Payload, "tool_name")
		if args, ok := payloadRaw(blk.Payload, "arguments"); ok {
			blk.ArgumentsJSON = string(args)
		}
	}
	if blk.Type == protocol.BlockTypeToolResult {
		blk.ResultJSON = b.GetPayloadJson()
	}
	if blk.Type == protocol.BlockTypeAttachment {
		blk.AttachmentID = b.GetAttachmentId()
	}
	return blk
}

// ---- LLM adapter -----------------------------------------------------------

type llmAdapter struct {
	client  hubv1connect.HubControlServiceClient
	modelID string
}

func (a *llmAdapter) Stream(ctx context.Context, req runtime.ChatRequest) (runtime.Stream, error) {
	stream := a.client.StreamChat(ctx)
	pb := &hubv1.StreamChatRequest{
		SessionId:            req.SessionID.String(),
		ModelId:              a.modelID,
		MessageId:            req.MessageID.String(),
		ParentMessageId:      optionalUUIDString(req.ParentMessageID),
		FencingToken:         req.FencingToken,
		IdempotencyKey:       req.IdempotencyKey,
		SystemPrompt:         req.SystemPrompt,
		Messages:             toProtoMessages(req.Messages),
		Tools:                toProtoTools(req.Tools),
		Temperature:          req.Temperature,
		MaxOutputTokens:      req.MaxOutputTokens,
		EnablePromptCache:    req.EnablePromptCache,
		EnableThinking:       req.EnableThinking,
		ThinkingBudgetTokens: req.ThinkingBudget,
	}
	if err := stream.Send(pb); err != nil {
		_ = stream.CloseRequest()
		return nil, err
	}
	return &chatStream{stream: stream}, nil
}

type chatStream struct {
	stream *connect.BidiStreamForClient[hubv1.StreamChatRequest, hubv1.StreamChatResponse]
	once   sync.Once
}

func (s *chatStream) Recv() (*runtime.StreamEvent, error) {
	resp, err := s.stream.Receive()
	if err != nil {
		return nil, err
	}
	return convertStreamEvent(resp)
}

func (s *chatStream) Close() error {
	var err error
	s.once.Do(func() {
		_ = s.stream.Send(&hubv1.StreamChatRequest{Cancel: true})
		err = s.stream.CloseRequest()
	})
	return err
}

func convertStreamEvent(resp *hubv1.StreamChatResponse) (*runtime.StreamEvent, error) {
	if resp == nil {
		return nil, nil
	}
	ev := &runtime.StreamEvent{SeqIndex: resp.GetSeqIndex()}
	ev.MessageID, _ = parseOptionalUUID(resp.GetMessageId())
	switch {
	case resp.GetTextDelta() != nil:
		ev.Kind = runtime.EventTextDelta
		ev.Text = resp.GetTextDelta().GetText()
	case resp.GetThinkingDelta() != nil:
		d := resp.GetThinkingDelta()
		ev.Kind = runtime.EventThinkingDelta
		ev.Text = d.GetThinking()
		ev.Thinking = &protocol.ThinkingPayload{
			Provider:         d.GetProvider(),
			Thinking:         d.GetThinking(),
			Signature:        d.GetSignature(),
			ThoughtSignature: d.GetThoughtSignature(),
		}
	case resp.GetToolUseDelta() != nil:
		d := resp.GetToolUseDelta()
		ev.Kind = runtime.EventToolUseDelta
		ev.ToolCallID = d.GetToolCallId()
		ev.ToolName = d.GetToolName()
		ev.ArgumentsDelta = d.GetArgumentsJsonDelta()
		ev.ToolComplete = d.GetComplete()
	case resp.GetUsage() != nil:
		u := resp.GetUsage()
		ev.Kind = runtime.EventUsage
		ev.Usage = runtime.TokenUsage{
			InputTokens:      u.GetInputTokens(),
			OutputTokens:     u.GetOutputTokens(),
			CacheReadTokens:  u.GetCacheReadTokens(),
			CacheWriteTokens: u.GetCacheWriteTokens(),
			CostUSD:          u.GetCostUsd(),
			SessionSpentUSD:  u.GetSessionSpentUsd(),
		}
	case resp.GetCompleted() != nil:
		ev.Kind = runtime.EventCompleted
		ev.StopReason = resp.GetCompleted().GetStopReason()
	case resp.GetError() != nil:
		e := resp.GetError()
		ev.Kind = runtime.EventError
		ev.ErrorCode = e.GetCode()
		ev.ErrorMessage = e.GetMessage()
		ev.Retryable = e.GetRetryable()
	default:
		return nil, nil
	}
	return ev, nil
}
