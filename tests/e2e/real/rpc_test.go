package real_e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	a2av1connect "github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	adminv1connect "github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1connect "github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	notificationv1connect "github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
	taggingv1connect "github.com/devcxl/agent-mesh/gen/proto/tagging/v1/taggingv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
)

type rpcClients struct {
	auth        authv1connect.AuthServiceClient
	a2a         a2av1connect.DelegationServiceClient
	admin       adminv1connect.AdminServiceClient
	board       taskv1connect.TaskBoardServiceClient
	hub         hubv1connect.HubControlServiceClient
	storage     hubv1connect.StorageServiceClient
	approvals   hubv1connect.ApprovalServiceClient
	notify      notificationv1connect.NotificationServiceClient
	vault       hubv1connect.VaultServiceClient
	checkpoints hubv1connect.CheckpointServiceClient
	tagging     taggingv1connect.TaggingServiceClient
}

type bearerHeaders struct {
	token       string
	workspaceID string
}

func (a bearerHeaders) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+a.token)
		req.Header().Set("X-Workspace-Id", a.workspaceID)
		return next(ctx, req)
	}
}

func (a bearerHeaders) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+a.token)
		conn.RequestHeader().Set("X-Workspace-Id", a.workspaceID)
		return conn
	}
}

func (a bearerHeaders) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func newClients(hubURL, token, workspaceID string) rpcClients {
	httpClient := &http.Client{Timeout: 60 * time.Second}
	opts := []connect.ClientOption{connect.WithInterceptors(bearerHeaders{token: token, workspaceID: workspaceID})}
	return rpcClients{
		auth:        authv1connect.NewAuthServiceClient(httpClient, hubURL, opts...),
		a2a:         a2av1connect.NewDelegationServiceClient(httpClient, hubURL, opts...),
		admin:       adminv1connect.NewAdminServiceClient(httpClient, hubURL, opts...),
		board:       taskv1connect.NewTaskBoardServiceClient(httpClient, hubURL, opts...),
		hub:         hubv1connect.NewHubControlServiceClient(httpClient, hubURL, opts...),
		storage:     hubv1connect.NewStorageServiceClient(httpClient, hubURL, opts...),
		approvals:   hubv1connect.NewApprovalServiceClient(httpClient, hubURL, opts...),
		notify:      notificationv1connect.NewNotificationServiceClient(httpClient, hubURL, opts...),
		vault:       hubv1connect.NewVaultServiceClient(httpClient, hubURL, opts...),
		checkpoints: hubv1connect.NewCheckpointServiceClient(httpClient, hubURL, opts...),
		tagging:     taggingv1connect.NewTaggingServiceClient(httpClient, hubURL, opts...),
	}
}

func firstColumnID(t *testing.T, clients rpcClients, workspaceID string) string {
	t.Helper()
	resp, err := clients.board.GetBoard(context.Background(), connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: workspaceID}))
	if err != nil {
		t.Fatalf("GetBoard: %v", err)
	}
	columns := resp.Msg.GetColumns()
	if len(columns) == 0 {
		t.Fatal("default board has no columns")
	}
	return columns[0].GetId()
}

// pushMessageText pushes one complete user message and returns its id. Task
// sessions already persist their task description as the first user message;
// this helper covers explicit follow-up/append regression paths.
func pushMessageText(t *testing.T, client hubv1connect.HubControlServiceClient, sessionID, text string) string {
	t.Helper()
	return pushMessageBlock(t, client, sessionID, text, hubv1.MessageRole_MESSAGE_ROLE_USER)
}

func pushMessageBlock(t *testing.T, client hubv1connect.HubControlServiceClient, sessionID, text string, role hubv1.MessageRole) string {
	t.Helper()
	messageID := uuid.NewString()
	resp, err := client.PushMessageBlocks(context.Background(), connect.NewRequest(&hubv1.PushMessageBlocksRequest{
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-message-" + messageID,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:     messageID,
			SeqIndex:      0,
			BlockType:     hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:       text,
			IsFinal:       true,
			MessageRole:   role,
			MessageStatus: hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}))
	if err != nil {
		t.Fatalf("PushMessageBlocks: %v", err)
	}
	if resp.Msg.GetAcceptedCount() == 0 {
		t.Fatal("PushMessageBlocks accepted no blocks")
	}
	return messageID
}
